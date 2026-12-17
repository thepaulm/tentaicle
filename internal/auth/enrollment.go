package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"
)

const enrollAgentPath = "/v1/auth/enroll-agent"

var (
	ErrEnrollmentUnavailable = errors.New("registry does not support enrollment using a saved login")
	errEnrollmentConflict    = errors.New("agent key or machine name is already enrolled")
	errMachineLimit          = errors.New("machine limit reached")
)

type agentEnrollment struct {
	Name      string `json:"name"`
	PublicKey []byte `json:"public_key"`
}

type enrolledAgent struct {
	Tokens
	Email string `json:"email"`
}

func (s *Service) enrollAgent(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		deny(w, http.StatusUnauthorized)
		return
	}
	var request agentEnrollment
	if !readJSON(w, r, &request) {
		return
	}
	if !validName(request.Name) || len(request.PublicKey) != ed25519.PublicKeySize {
		deny(w, http.StatusBadRequest)
		return
	}
	reply, err := s.Store.enrollAgent(r.Context(), token, request)
	switch {
	case err == nil:
		respond(w, reply)
	case errors.Is(err, ErrDenied):
		deny(w, http.StatusUnauthorized)
	case errors.Is(err, errEnrollmentConflict):
		deny(w, http.StatusConflict)
	case errors.Is(err, errMachineLimit):
		deny(w, http.StatusUnprocessableEntity)
	default:
		deny(w, http.StatusInternalServerError)
	}
}

func (s *Store) enrollAgent(ctx context.Context, token string, request agentEnrollment) (enrolledAgent, error) {
	var reply enrolledAgent
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		client, err := authenticate(ctx, tx, token)
		if err != nil || client.Role != "client" {
			return ErrDenied
		}
		err = tx.QueryRowContext(ctx, "SELECT email FROM users WHERE id=? AND issuer IS NOT NULL AND subject IS NOT NULL", client.User).Scan(&reply.Email)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		if err != nil {
			return err
		}
		reply.User, reply.Name = client.User, request.Name
		// An identical request can recover a lost response without replacing a machine.
		err = tx.QueryRowContext(ctx, "SELECT id FROM agents WHERE user_id=? AND name=? AND public_key=? AND revoked=0",
			client.User, request.Name, request.PublicKey).Scan(&reply.Agent)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var conflict bool
		err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM agents WHERE public_key=? OR (user_id=? AND name=? AND revoked=0))",
			request.PublicKey, client.User, request.Name).Scan(&conflict)
		if err != nil {
			return err
		}
		if conflict {
			return errEnrollmentConflict
		}
		reply.Agent = randomToken()
		return insertAgent(ctx, tx, reply.Tokens, request.PublicKey)
	})
	return reply, err
}

func insertAgent(ctx context.Context, tx *sql.Tx, identity Tokens, publicKey []byte) error {
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM agents WHERE user_id=? AND revoked=0", identity.User).Scan(&count); err != nil {
		return err
	}
	if count >= 128 {
		return errMachineLimit
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO agents(id,user_id,name,public_key) VALUES(?,?,?,?)",
		identity.Agent, identity.User, identity.Name, publicKey)
	return err
}

// EnrollWithLogin uses a saved client login to authorize the agent's separate key.
func (c *Client) EnrollWithLogin(ctx context.Context, login *Client, name string) error {
	if c.Role != "agent" || login.Role != "client" || c.Origin != login.Origin {
		return errors.New("agent enrollment requires a client login on the same registry")
	}
	if !validName(name) {
		return errors.New(identityNameRequirements)
	}
	var seed string
	var publicKey ed25519.PublicKey
	if err := c.withState(ctx, func(state *LocalState) error {
		if state.ID != "" {
			return errors.New("machine is already enrolled")
		}
		if state.Pending != nil && state.Name == name && state.Pending.Expires > time.Now().Unix() {
			// Continue an existing browser approval using the key it authorized.
			return ErrEnrollmentUnavailable
		}
		if state.Pending == nil && state.Name == name && state.Seed != "" {
			key, err := DecodePrivateKey([]byte(state.Seed))
			if err != nil {
				return err
			}
			publicKey, seed = key.Public().(ed25519.PublicKey), state.Seed
			return nil
		}
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		publicKey, seed = pub, base64.RawURLEncoding.EncodeToString(key.Seed())
		// Persist the key before registration so a retry can recover the same agent.
		state.Name, state.Seed, state.Pending = name, seed, nil
		return nil
	}); err != nil {
		return err
	}
	var reply enrolledAgent
	err := login.Authenticated(ctx, http.MethodPost, enrollAgentPath, agentEnrollment{Name: name, PublicKey: publicKey}, &reply)
	switch err {
	case httpStatusError(http.StatusNotFound), httpStatusError(http.StatusMethodNotAllowed):
		return ErrEnrollmentUnavailable
	case httpStatusError(http.StatusConflict):
		return errEnrollmentConflict
	case httpStatusError(http.StatusUnprocessableEntity):
		return errMachineLimit
	case nil:
	default:
		return err
	}
	email, err := normalizeEmail(reply.Email)
	if err != nil || reply.Agent == "" || reply.User == "" || reply.Name != name {
		return errors.New("registry enrollment response does not match the requested identity")
	}
	return c.withState(ctx, func(state *LocalState) error {
		if state.ID != "" || state.Pending != nil || state.Seed != seed || state.Name != name {
			return errors.New("agent enrollment was superseded by another process")
		}
		state.ID, state.User, state.ApproverEmail = reply.Agent, reply.User, email
		return nil
	})
}
