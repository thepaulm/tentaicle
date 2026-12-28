package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/thepaulm/tentaicle/internal/registry"
	"golang.org/x/sys/unix"
)

type LocalState struct {
	ApproverEmail string           `json:"approver_email,omitempty"`
	Origin        string           `json:"registry"`
	Role          string           `json:"role"`
	Name          string           `json:"name,omitempty"`
	ID            string           `json:"id,omitempty"`
	User          string           `json:"user,omitempty"`
	Seed          string           `json:"private_seed,omitempty"`
	Tokens        Tokens           `json:"tokens,omitempty"`
	Rotation      string           `json:"rotation_id,omitempty"`
	Pending       *PendingApproval `json:"pending,omitempty"`
}

func DefaultStateDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "tentaicle"), nil
	}
	if base := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(base) {
		return filepath.Join(base, "tentaicle"), nil
	}
	return filepath.Join(home, ".local", "state", "tentaicle"), nil
}
func statePath(dir, role string) string { return filepath.Join(dir, role+".json") }
func LoadState(dir, role string) (LocalState, error) {
	data, err := registry.ReadPrivateFile(statePath(dir, role))
	if err != nil {
		return LocalState{}, err
	}
	var state LocalState
	if json.Unmarshal(data, &state) != nil || state.Role != role {
		return LocalState{}, errors.New("invalid saved identity")
	}
	return state, nil
}
func saveState(dir string, state LocalState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".identity-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(f.Name(), statePath(dir, state.Role)); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

type Client struct {
	Origin, Dir, Role string
	HTTP              *http.Client
	mu                sync.Mutex
}

type httpStatusError int

func (status httpStatusError) Error() string {
	return fmt.Sprintf("registry request failed (HTTP %d)", status)
}

func NewClient(origin, dir, role, caFile string) (*Client, error) {
	if role != "client" && role != "agent" {
		return nil, errors.New("invalid identity role")
	}
	var err error
	if dir == "" {
		dir, err = DefaultStateDir()
		if err != nil {
			return nil, err
		}
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if origin == "" {
		state, err := LoadState(dir, role)
		if err != nil {
			return nil, errors.New("specify --registry for the first login or enrollment")
		}
		origin = state.Origin
	}
	origin, err = Origin(origin)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("identity directory must have owner-only permissions (chmod 700)")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13}
	if caFile != "" {
		roots, err := x509.SystemCertPool()
		if err != nil {
			roots = x509.NewCertPool()
		}
		data, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		if !roots.AppendCertsFromPEM(data) {
			return nil, errors.New("invalid registry CA")
		}
		tlsConfig.RootCAs = roots
	}
	transport := &http.Transport{TLSClientConfig: tlsConfig, Proxy: http.ProxyFromEnvironment}
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("registry redirects are disabled") }}
	return &Client{Origin: origin, Dir: dir, Role: role, HTTP: client}, nil
}
func (c *Client) Close() { c.HTTP.CloseIdleConnections() }
func (c *Client) withState(ctx context.Context, f func(*LocalState) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	lock, err := os.OpenFile(filepath.Join(c.Dir, c.Role+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	for {
		err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if err != unix.EWOULDBLOCK && err != unix.EAGAIN {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	state, err := LoadState(c.Dir, c.Role)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		state = LocalState{Origin: c.Origin, Role: c.Role}
	}
	if state.Origin != c.Origin {
		return errors.New("saved identity belongs to another registry; use a separate --state-dir")
	}
	if err := f(&state); err != nil {
		return err
	}
	return saveState(c.Dir, state)
}
func (c *Client) Request(ctx context.Context, method, path, bearer string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Origin+path, body)
	if err != nil {
		return errors.New("invalid registry request")
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("registry request failed over verified HTTPS")
	}
	defer res.Body.Close()
	if res.StatusCode == 401 || res.StatusCode == 403 {
		return ErrDenied
	}
	if res.StatusCode != http.StatusOK {
		return httpStatusError(res.StatusCode)
	}
	if out == nil {
		return nil
	}
	reader := io.LimitReader(res.Body, 256*1024+1)
	data, err := io.ReadAll(reader)
	if err != nil || len(data) > 256*1024 {
		return errors.New("registry response exceeds limit")
	}
	if json.Unmarshal(data, out) != nil {
		return errors.New("invalid registry response")
	}
	return nil
}

func (c *Client) Approval(ctx context.Context, name, approverEmail string, replace bool, output io.Writer) error {
	if !validName(name) {
		return errors.New(identityNameRequirements)
	}
	if c.Role == "agent" {
		email, err := normalizeEmail(approverEmail)
		if err != nil {
			return errors.New("agent enrollment requires --approver-email with the intended Google account address")
		}
		approverEmail = email
	}
	var pending PendingApproval
	err := c.withState(ctx, func(state *LocalState) error {
		if c.Role == "agent" && state.ID != "" && !replace {
			if state.Name != name {
				return errors.New("startup name does not match the enrolled machine")
			}
			return errors.New("machine is already enrolled")
		}
		if state.Pending != nil && state.Pending.Expires > time.Now().Unix() && state.Name == name && state.ApproverEmail == approverEmail && !replace {
			pending = *state.Pending
			return nil
		}
		req := ApprovalRequest{Kind: c.Role, Name: name, Replace: replace, ApproverEmail: approverEmail}
		if c.Role == "agent" {
			pub, key, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				return err
			}
			state.Seed = base64.RawURLEncoding.EncodeToString(key.Seed())
			req.PublicKey = pub
		}
		if err := c.Request(ctx, http.MethodPost, "/v1/auth/approvals", "", req, &pending); err != nil {
			return err
		}
		state.Pending, state.Name, state.ApproverEmail = &pending, name, approverEmail
		if c.Role == "agent" {
			state.ID, state.User = "", ""
			state.Tokens = Tokens{}
		}
		return nil
	})
	if err != nil {
		return err
	}
	account := "an allowed Google account"
	if c.Role == "agent" {
		account = approverEmail
	}
	fmt.Fprintf(output, "Open %s\nEnter code: %s\nApprove %s %q after signing in with %s.\n", pending.URL, pending.Code, c.Role, name, account)
	deadline := time.Unix(pending.Expires, 0)
	pollCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		select {
		case <-pollCtx.Done():
			return errors.New("approval expired or canceled; start login or enrollment again")
		case <-time.After(2 * time.Second):
		}
		var reply struct {
			Status string  `json:"status"`
			Tokens *Tokens `json:"tokens"`
		}
		if err := c.Request(pollCtx, http.MethodPost, "/v1/auth/poll", "", map[string]string{"poll_token": pending.PollToken}, &reply); err != nil {
			return err
		}
		if reply.Status == "pending" {
			continue
		}
		if reply.Status != "approved" || reply.Tokens == nil {
			return errors.New("invalid approval response")
		}
		tokens := *reply.Tokens
		if tokens.User == "" || (c.Role == "client" && (tokens.Device == "" || tokens.Refresh == "" || tokens.Access == "")) || (c.Role == "agent" && (tokens.Agent == "" || tokens.Name != name)) {
			return errors.New("approval response does not match requested identity")
		}
		err := c.withState(ctx, func(state *LocalState) error {
			if state.Pending == nil || state.Pending.PollToken != pending.PollToken {
				return errors.New("approval was superseded by another process")
			}
			state.Pending = nil
			state.Tokens = tokens
			state.User = tokens.User
			state.Rotation = ""
			state.ID = tokens.Device
			if c.Role == "agent" {
				state.ID = tokens.Agent
			}
			return nil
		})
		if err == nil {
			fmt.Fprintf(output, "Approved %s %q.\n", c.Role, name)
		}
		return err
	}
}

func (c *Client) Access(ctx context.Context) (string, error) {
	var access string
	err := c.withState(ctx, func(state *LocalState) error {
		if state.ID == "" {
			return errors.New("no approved identity; run login or agent enroll first")
		}
		if state.Tokens.Access != "" && state.Tokens.Expires > time.Now().Add(30*time.Second).Unix() {
			access = state.Tokens.Access
			return nil
		}
		var tokens Tokens
		if c.Role == "client" {
			if state.Rotation == "" {
				state.Rotation = randomToken()
				if err := saveState(c.Dir, *state); err != nil {
					return err
				}
			}
			request := map[string]string{"device_id": state.ID, "refresh_token": state.Tokens.Refresh, "rotation_id": state.Rotation}
			if err := c.Request(ctx, http.MethodPost, "/v1/auth/refresh", "", request, &tokens); err != nil {
				return err
			}
			if tokens.Device != state.ID || tokens.User != state.User || tokens.Refresh == "" {
				return errors.New("refreshed identity does not match saved device")
			}
		} else {
			key, err := DecodePrivateKey([]byte(state.Seed))
			if err != nil {
				return err
			}
			var challenge struct {
				Nonce string `json:"nonce"`
			}
			if err := c.Request(ctx, http.MethodPost, "/v1/auth/challenge", "", map[string]string{"agent_id": state.ID}, &challenge); err != nil {
				return err
			}
			sig := ed25519.Sign(key, AgentProof(c.Origin, state.ID, challenge.Nonce))
			request := map[string]string{"agent_id": state.ID, "nonce": challenge.Nonce, "signature": base64.RawURLEncoding.EncodeToString(sig)}
			if err := c.Request(ctx, http.MethodPost, "/v1/auth/agent-token", "", request, &tokens); err != nil {
				return err
			}
			if tokens.User != state.User {
				return errors.New("agent identity does not match saved account")
			}
		}
		if tokens.Access == "" || tokens.Expires <= time.Now().Unix() {
			return errors.New("invalid access token response")
		}
		state.Tokens = tokens
		state.Rotation = ""
		access = tokens.Access
		return nil
	})
	return access, err
}
func (c *Client) Authenticated(ctx context.Context, method, path string, in, out any) error {
	access, err := c.Access(ctx)
	if err != nil {
		return err
	}
	return c.Request(ctx, method, path, access, in, out)
}

// RevokeMachine disables an enrollment by ID when available, or by its name.
func (c *Client) RevokeMachine(ctx context.Context, name, id string) error {
	request := map[string]string{"kind": "agent"}
	if id != "" {
		request["id"] = id
	} else {
		request["name"] = name
	}
	return c.Authenticated(ctx, http.MethodPost, "/v1/auth/revoke", request, nil)
}

// SignedInEmail returns the email attached to the verified registry account.
func (c *Client) SignedInEmail(ctx context.Context) (string, error) {
	var reply struct {
		Email string `json:"email"`
	}
	if err := c.Authenticated(ctx, http.MethodGet, "/v1/auth/account", nil, &reply); err != nil {
		return "", err
	}
	return normalizeEmail(reply.Email)
}

func (c *Client) Enrolled(ctx context.Context, name, approverEmail string) (bool, error) {
	state, err := LoadState(c.Dir, c.Role)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if state.Origin != c.Origin {
		return false, errors.New("saved identity belongs to another registry")
	}
	if state.ID == "" {
		return false, nil
	}
	if name != "" && name != state.Name {
		return false, errors.New("startup name does not match the enrolled machine")
	}
	if approverEmail != "" && !strings.EqualFold(strings.TrimSpace(approverEmail), state.ApproverEmail) {
		return false, errors.New("approver email does not match saved enrollment; omit --approver-email to reuse the existing identity or explicitly re-enroll with --replace")
	}
	return true, nil
}
func (c *Client) Logout(ctx context.Context) error {
	state, err := LoadState(c.Dir, "client")
	if err != nil {
		return err
	}
	if err := c.Authenticated(ctx, http.MethodPost, "/v1/auth/revoke", map[string]string{"kind": "client", "id": state.ID}, nil); err != nil && !errors.Is(err, ErrDenied) {
		return err
	}
	return c.withState(ctx, func(state *LocalState) error { *state = LocalState{Origin: c.Origin, Role: "client"}; return nil })
}

func SafeDeviceName() string {
	name, err := os.Hostname()
	if err != nil || !validName(name) {
		return "desktop"
	}
	return strings.TrimSpace(name)
}
