package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/thepaulm/tentaicle/internal/registry"
)

const LeaseLifetime = 90 * time.Second
const LeaseInterval = 30 * time.Second

type Claims struct {
	Kind        string `json:"kind"`
	Key         string `json:"key_id"`
	Issuer      string `json:"issuer"`
	User        string `json:"user"`
	Device      string `json:"device"`
	Agent       string `json:"agent"`
	Connection  string `json:"connection"`
	Fingerprint string `json:"fingerprint"`
	Action      string `json:"action"`
	Issued      int64  `json:"issued_at"`
	Expires     int64  `json:"expires_at"`
}

func (s *Service) sign(c Claims) (string, error) {
	c.Key, c.Issuer, c.Action = s.keyID, s.Origin, "terminal"
	c.Issued = time.Now().Unix()
	c.Expires = time.Now().Add(LeaseLifetime).Unix()
	data, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(data)
	sig := ed25519.Sign(s.signingKey, []byte("tentaicle-grant-v1."+payload))
	return payload + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func VerifyGrant(token string, keys map[string]string, origin string) (Claims, error) {
	c := Claims{}
	if len(token) > 4096 {
		return c, ErrDenied
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return c, ErrDenied
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return c, ErrDenied
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(&c) != nil {
		return c, ErrDenied
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return c, ErrDenied
	}
	public, err := base64.RawURLEncoding.DecodeString(keys[c.Key])
	if err != nil || len(public) != ed25519.PublicKeySize {
		return c, ErrDenied
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !ed25519.Verify(public, []byte("tentaicle-grant-v1."+parts[0]), sig) {
		return c, ErrDenied
	}
	now := time.Now().Unix()
	if (c.Kind != "grant" && c.Kind != "lease") || c.Issuer != origin || c.Action != "terminal" || c.User == "" || c.Device == "" || c.Agent == "" || c.Connection == "" || len(c.Fingerprint) != 64 || c.Expires <= now || c.Issued > now+60 || c.Expires <= c.Issued || c.Expires-c.Issued > int64(LeaseLifetime/time.Second) {
		return Claims{}, ErrDenied
	}
	return c, nil
}
func SameConnection(a, b Claims) bool {
	return a.Issuer == b.Issuer && a.User == b.User && a.Device == b.Device && a.Agent == b.Agent && a.Connection == b.Connection && a.Fingerprint == b.Fingerprint && a.Action == b.Action
}
func (s *Service) KeySet() map[string]string {
	return map[string]string{s.keyID: base64.RawURLEncoding.EncodeToString(s.signingKey.Public().(ed25519.PublicKey))}
}
func (s *Service) NewConnection(ctx context.Context, client, agent registry.Credential, id, fingerprint string) (string, error) {
	if client.Role != "client" || agent.Role != "agent" || client.User != agent.User || len(fingerprint) != 64 {
		return "", ErrDenied
	}
	var token string
	err := s.Store.transaction(ctx, func(tx *sql.Tx) error {
		if !activeIdentity(ctx, tx, client) || !activeIdentity(ctx, tx, agent) {
			return ErrDenied
		}
		var err error
		token, err = s.sign(Claims{Kind: "grant", User: client.User, Device: client.ID, Agent: agent.ID, Connection: id, Fingerprint: fingerprint})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO connections(id,user_id,device_id,agent_id,fingerprint,expires) VALUES(?,?,?,?,?,?)", id, client.User, client.ID, agent.ID, fingerprint, time.Now().Add(LeaseLifetime).Unix())
		return err
	})
	return token, err
}
func (s *Service) Renew(ctx context.Context, client registry.Credential, id string) (string, error) {
	if client.Role != "client" {
		return "", ErrDenied
	}
	var token string
	err := s.Store.transaction(ctx, func(tx *sql.Tx) error {
		var user, device, agentID, fingerprint, name string
		if tx.QueryRowContext(ctx, "SELECT user_id,device_id,agent_id,fingerprint FROM connections WHERE id=? AND expires>?", id, time.Now().Unix()).Scan(&user, &device, &agentID, &fingerprint) != nil {
			return ErrDenied
		}
		if user != client.User || device != client.ID || !activeIdentity(ctx, tx, client) {
			return ErrDenied
		}
		if tx.QueryRowContext(ctx, "SELECT name FROM agents WHERE id=? AND revoked=0", agentID).Scan(&name) != nil {
			return ErrDenied
		}
		if !activeIdentity(ctx, tx, registry.Credential{ID: agentID, Role: "agent", User: user, Machine: name}) {
			return ErrDenied
		}
		var err error
		token, err = s.sign(Claims{Kind: "lease", User: user, Device: device, Agent: agentID, Connection: id, Fingerprint: fingerprint})
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE connections SET expires=? WHERE id=?", time.Now().Add(LeaseLifetime).Unix(), id)
		return err
	})
	return token, err
}
func DecodePrivateKey(data []byte) (ed25519.PrivateKey, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(decoded) != ed25519.SeedSize {
		return nil, errors.New("signing key must be a base64url Ed25519 seed")
	}
	return ed25519.NewKeyFromSeed(decoded), nil
}
