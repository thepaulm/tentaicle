package auth

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thepaulm/tentaicle/internal/terminal"
)

type memoryWire struct{ in, out chan []byte }

func (w memoryWire) Send(ctx context.Context, data []byte) error {
	select {
	case w.out <- append([]byte(nil), data...):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (w memoryWire) Receive(ctx context.Context) ([]byte, error) {
	select {
	case data := <-w.in:
		return data, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func wirePair() (terminal.Wire, terminal.Wire) {
	a, b := make(chan []byte, 4), make(chan []byte, 4)
	return memoryWire{in: a, out: b}, memoryWire{in: b, out: a}
}
func signedTestGrant(t *testing.T, f *testAuth, c Claims) string {
	t.Helper()
	c.Key, c.Issuer, c.Action = f.s.keyID, f.s.Origin, "terminal"
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	payload := base64.RawURLEncoding.EncodeToString(data)
	sig := ed25519.Sign(f.s.signingKey, []byte("tentaicle-grant-v1."+payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(sig)
}
func TestAuthorizationMustPrecedeTerminalStartAndMatchDTLS(t *testing.T) {
	f := authFixture(t)
	claims := Claims{Kind: "grant", User: "user", Device: "device", Agent: "agent", Connection: "connection", Fingerprint: strings.Repeat("a", 64), Issued: time.Now().Unix(), Expires: time.Now().Add(time.Minute).Unix()}
	token := signedTestGrant(t, f, claims)
	agent, client := wirePair()
	client.Send(f.ctx, []byte{1, 1})
	if _, _, _, err := AuthorizeAgent(f.ctx, agent, token, f.s.KeySet(), f.s.Origin, "user", "agent", "connection", claims.Fingerprint); err == nil {
		t.Fatal("terminal start accepted without grant")
	}
	for _, bad := range []struct{ user, agent, id, fingerprint string }{{"other", "agent", "connection", claims.Fingerprint}, {"user", "other", "connection", claims.Fingerprint}, {"user", "agent", "other", claims.Fingerprint}, {"user", "agent", "connection", strings.Repeat("b", 64)}} {
		agent, _ := wirePair()
		if _, _, _, err := AuthorizeAgent(f.ctx, agent, token, f.s.KeySet(), f.s.Origin, bad.user, bad.agent, bad.id, bad.fingerprint); err == nil {
			t.Fatal("grant accepted on a different connection or DTLS certificate")
		}
	}
}
func TestAuthorizationExpiresWithoutLeaseAndFiltersRenewalFrames(t *testing.T) {
	f := authFixture(t)
	claims := Claims{Kind: "grant", User: "user", Device: "device", Agent: "agent", Connection: "connection", Fingerprint: strings.Repeat("a", 64), Issued: time.Now().Unix(), Expires: time.Now().Unix() + 2}
	token := signedTestGrant(t, f, claims)
	agent, client := wirePair()
	done := make(chan error, 1)
	go func() { done <- AuthorizeClient(f.ctx, client, token) }()
	ctx, wire, cancel, err := AuthorizeAgent(f.ctx, agent, token, f.s.KeySet(), f.s.Origin, "user", "agent", "connection", claims.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// Lease frames are consumed by authorization and never reach the PTY layer.
	claims.Kind = "lease"
	lease := signedTestGrant(t, f, claims)
	if err := client.Send(f.ctx, append([]byte{authVersion, authLease}, []byte(lease)...)); err != nil {
		t.Fatal(err)
	}
	if err := client.Send(f.ctx, []byte{1, 2, 'x'}); err != nil {
		t.Fatal(err)
	}
	frame, err := wire.Receive(ctx)
	if err != nil || len(frame) != 3 || frame[0] != 1 {
		t.Fatal("lease leaked into terminal frames")
	}
	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("missing lease did not expire authorization")
	}
	if _, err := wire.Receive(ctx); err == nil {
		t.Fatal("input accepted after authorization expired")
	}
}
func TestSignedExpiredAndOverlongGrantsAreRejected(t *testing.T) {
	f := authFixture(t)
	claims := Claims{Kind: "grant", User: "user", Device: "device", Agent: "agent", Connection: "connection", Fingerprint: strings.Repeat("a", 64), Issued: time.Now().Add(-2 * time.Minute).Unix(), Expires: time.Now().Add(-time.Minute).Unix()}
	if _, err := VerifyGrant(signedTestGrant(t, f, claims), f.s.KeySet(), f.s.Origin); !errors.Is(err, ErrDenied) {
		t.Fatal("expired signed grant accepted")
	}
	claims.Issued = time.Now().Unix()
	claims.Expires = time.Now().Add(time.Hour).Unix()
	if _, err := VerifyGrant(signedTestGrant(t, f, claims), f.s.KeySet(), f.s.Origin); !errors.Is(err, ErrDenied) {
		t.Fatal("overlong signed grant accepted")
	}
}

type leaseNotice struct {
	terminal.Wire
	sent chan struct{}
	once sync.Once
}

func (w *leaseNotice) Send(ctx context.Context, frame []byte) error {
	if err := w.Wire.Send(ctx, frame); err != nil {
		return err
	}
	if len(frame) > 2 && frame[0] == authVersion && frame[1] == authLease {
		w.once.Do(func() { close(w.sent) })
	}
	return nil
}
func TestClientRenewsLeaseOverHTTPSAndExtendsAgentDeadline(t *testing.T) {
	f := authFixture(t)
	user := f.user(t, "alice@example.test", "alice")
	tokens := approvedClient(t, f, user, "desktop")
	agent, key := approvedAgent(t, f, user, "office")
	clientIdentity, err := f.s.Authenticate(f.ctx, tokens.Access)
	if err != nil {
		t.Fatal(err)
	}
	agentTokens := agentAccess(t, f, agent.Agent, key)
	agentIdentity, err := f.s.Authenticate(f.ctx, agentTokens.Access)
	if err != nil {
		t.Fatal(err)
	}
	grantToken, err := f.s.NewConnection(f.ctx, clientIdentity, agentIdentity, randomToken(), strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	grant, err := VerifyGrant(grantToken, f.s.KeySet(), f.s.Origin)
	if err != nil {
		t.Fatal(err)
	}
	grant.Expires = time.Now().Unix() + 2
	grantToken = signedTestGrant(t, f, grant)
	api, err := NewClient(f.http.URL, filepath.Join(t.TempDir(), "identity"), "client", testCA(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	if err := api.withState(f.ctx, func(state *LocalState) error {
		state.ID = tokens.Device
		state.User = user
		state.Tokens = tokens
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	serverWire, clientWire := wirePair()
	authorized := make(chan error, 1)
	go func() { authorized <- AuthorizeClient(f.ctx, clientWire, grantToken) }()
	ctx, guard, stop, err := AuthorizeAgent(f.ctx, serverWire, grantToken, f.s.KeySet(), f.s.Origin, user, agent.Agent, grant.Connection, grant.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := <-authorized; err != nil {
		t.Fatal(err)
	}
	renewCtx, cancelRenew := context.WithCancel(ctx)
	renewDone := make(chan struct{})
	notice := &leaseNotice{Wire: clientWire, sent: make(chan struct{})}
	go func() {
		defer close(renewDone)
		api.renewConnectionEvery(renewCtx, notice, grant, f.s.KeySet(), 10*time.Millisecond)
	}()
	defer func() { cancelRenew(); <-renewDone }()
	read := make(chan []byte, 1)
	go func() { frame, _ := guard.Receive(ctx); read <- frame }()
	select {
	case <-notice.sent:
	case <-f.ctx.Done():
		t.Fatal("client did not send a renewed lease")
	}
	if err := clientWire.Send(ctx, []byte{1, 2, 'x'}); err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-read:
		if len(frame) != 3 || frame[0] != 1 {
			t.Fatal("lease was not filtered")
		}
	case <-f.ctx.Done():
		t.Fatal("agent did not accept renewed connection")
	}
	if guard.(*authorizedWire).expires.Load() <= grant.Expires {
		t.Fatal("valid lease did not extend agent authorization")
	}
}

func TestReplayedLeaseCannotExtendLocallyCappedDeadlineUnderClockSkew(t *testing.T) {
	f := authFixture(t)
	now := time.Now().Unix()
	claims := Claims{Kind: "grant", User: "user", Device: "device", Agent: "agent", Connection: "connection", Fingerprint: strings.Repeat("a", 64), Issued: now + 30, Expires: now + 120}
	token := signedTestGrant(t, f, claims)
	agent, client := wirePair()
	authorized := make(chan error, 1)
	go func() { authorized <- AuthorizeClient(f.ctx, client, token) }()
	ctx, wire, stop, err := AuthorizeAgent(f.ctx, agent, token, f.s.KeySet(), f.s.Origin, "user", "agent", "connection", claims.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err := <-authorized; err != nil {
		t.Fatal(err)
	}
	before := wire.(*authorizedWire).expires.Load()
	if before > now+90 {
		t.Fatal("clock skew extended the maximum lease duration")
	}
	// A later replay must not recompute the same token's local 90-second cap.
	time.Sleep(1100 * time.Millisecond)
	claims.Kind = "lease"
	replayed := signedTestGrant(t, f, claims)
	if err := client.Send(ctx, append([]byte{authVersion, authLease}, []byte(replayed)...)); err != nil {
		t.Fatal(err)
	}
	if err := client.Send(ctx, []byte{1, 2, 'x'}); err != nil {
		t.Fatal(err)
	}
	if _, err := wire.Receive(ctx); err != nil {
		t.Fatal(err)
	}
	if wire.(*authorizedWire).expires.Load() != before {
		t.Fatal("replayed permission extended the deadline without coordinator renewal")
	}
}
