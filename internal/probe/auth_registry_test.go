package probe

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/thepaulm/tentaicle/internal/auth"
	"github.com/thepaulm/tentaicle/internal/registry"
)

// This coordinator fixture exercises the real approved-identity signaling and
// DTLS grant gate. Browser login and Google token verification have independent
// HTTP integration tests in auth, using a local identity provider.
type approvedAuthority struct {
	key    ed25519.PrivateKey
	origin string
	tokens map[string]registry.Credential
}

func (a *approvedAuthority) Authenticate(_ context.Context, token string) (registry.Credential, error) {
	c, ok := a.tokens[token]
	if !ok {
		return c, auth.ErrDenied
	}
	return c, nil
}
func (a *approvedAuthority) Allowed(_ context.Context, c registry.Credential) bool {
	for _, known := range a.tokens {
		if known.ID == c.ID && known.User == c.User && known.Role == c.Role {
			return true
		}
	}
	return false
}
func (a *approvedAuthority) Machines(_ context.Context, user string) ([]registry.Credential, error) {
	result := []registry.Credential{}
	for _, c := range a.tokens {
		if c.User == user && c.Role == "agent" {
			result = append(result, c)
		}
	}
	return result, nil
}
func (a *approvedAuthority) KeySet() map[string]string {
	return map[string]string{"test": base64.RawURLEncoding.EncodeToString(a.key.Public().(ed25519.PublicKey))}
}
func (a *approvedAuthority) NewConnection(_ context.Context, client, agent registry.Credential, id, fingerprint string) (string, error) {
	claims := auth.Claims{Kind: "grant", Key: "test", Issuer: a.origin, User: client.User, Device: client.ID, Agent: agent.ID, Connection: id, Fingerprint: fingerprint, Action: "terminal", Issued: time.Now().Unix(), Expires: time.Now().Add(auth.LeaseLifetime).Unix()}
	data, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(data)
	sig := ed25519.Sign(a.key, []byte("tentaicle-grant-v1."+payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}
