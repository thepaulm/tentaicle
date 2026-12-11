package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/thepaulm/tentaicle/internal/registry"
)

const accessLifetime = 5 * time.Minute
const refreshLifetime = 30 * 24 * time.Hour
const identityNameRequirements = "name must contain 1 to 64 letters, digits, dots, underscores, or hyphens, starting with a letter or digit"

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func randomToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("cryptographic randomness unavailable")
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}
func validName(name string) bool { return namePattern.MatchString(name) }

type Tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token,omitempty"`
	Device  string `json:"device_id,omitempty"`
	Expires int64  `json:"expires_at"`
	Agent   string `json:"agent_id,omitempty"`
	User    string `json:"user_id,omitempty"`
	Name    string `json:"name,omitempty"`
}

func activeIdentity(ctx context.Context, q queryer, c registry.Credential) bool {
	if !enabled(ctx, q, c.User) {
		return false
	}
	var one int
	switch c.Role {
	case "client":
		return q.QueryRowContext(ctx, "SELECT 1 FROM devices WHERE id=? AND user_id=? AND revoked=0 AND expires>?", c.ID, c.User, time.Now().Unix()).Scan(&one) == nil
	case "agent":
		return q.QueryRowContext(ctx, "SELECT 1 FROM agents WHERE id=? AND user_id=? AND name=? AND revoked=0", c.ID, c.User, c.Machine).Scan(&one) == nil
	}
	return false
}
func (s *Service) Authenticate(ctx context.Context, token string) (registry.Credential, error) {
	return authenticate(ctx, s.Store.db, token)
}

func authenticate(ctx context.Context, q queryer, token string) (registry.Credential, error) {
	c := registry.Credential{}
	if len(token) < 32 || len(token) > 128 {
		return c, ErrDenied
	}
	err := q.QueryRowContext(ctx, "SELECT role,identity_id,user_id FROM access_tokens WHERE hash=? AND expires>?", hash(token), time.Now().Unix()).Scan(&c.Role, &c.ID, &c.User)
	if err != nil {
		return c, ErrDenied
	}
	if c.Role == "agent" {
		if err := q.QueryRowContext(ctx, "SELECT name FROM agents WHERE id=?", c.ID).Scan(&c.Machine); err != nil {
			return c, ErrDenied
		}
	}
	if !activeIdentity(ctx, q, c) {
		return registry.Credential{}, ErrDenied
	}
	return c, nil
}
func (s *Service) Allowed(ctx context.Context, c registry.Credential) bool {
	return activeIdentity(ctx, s.Store.db, c)
}
func (s *Service) Machines(ctx context.Context, user string) ([]registry.Credential, error) {
	if !enabled(ctx, s.Store.db, user) {
		return nil, ErrDenied
	}
	rows, err := s.Store.db.QueryContext(ctx, "SELECT id,name,last_seen FROM agents WHERE user_id=? AND revoked=0 ORDER BY name", user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []registry.Credential{}
	for rows.Next() {
		c := registry.Credential{User: user, Role: "agent"}
		if err := rows.Scan(&c.ID, &c.Machine, &c.LastSeen); err != nil {
			return nil, err
		}
		result = append(result, c)
	}
	return result, rows.Err()
}
func (s *Service) RecordAgentSeen(ctx context.Context, credential registry.Credential) {
	_, _ = s.Store.db.ExecContext(ctx, "UPDATE agents SET last_seen=? WHERE id=? AND revoked=0", time.Now().Unix(), credential.ID)
}

func issueAccess(ctx context.Context, q queryer, c registry.Credential) (Tokens, error) {
	if !activeIdentity(ctx, q, c) {
		return Tokens{}, ErrDenied
	}
	if _, err := q.ExecContext(ctx, "DELETE FROM access_tokens WHERE expires<?", time.Now().Unix()); err != nil {
		return Tokens{}, err
	}
	t := Tokens{Access: randomToken(), Expires: time.Now().Add(accessLifetime).Unix(), User: c.User}
	_, err := q.ExecContext(ctx, "INSERT INTO access_tokens(hash,role,identity_id,user_id,expires) VALUES(?,?,?,?,?)", hash(t.Access), c.Role, c.ID, c.User, t.Expires)
	return t, err
}

// Repeating the same refresh request derives the same replacement without
// storing its plaintext on the coordinator. The client saves rotation_id first.
func replacementRefresh(old, rotation string) string {
	return hash("tentaicle-refresh-v1\n" + old + "\n" + rotation)
}
func (s *Service) Refresh(ctx context.Context, device, secret, rotation string) (Tokens, error) {
	if len(secret) < 32 || len(secret) > 128 || len(rotation) < 32 || len(rotation) > 128 {
		return Tokens{}, ErrDenied
	}
	var result Tokens
	replay := false
	err := s.Store.transaction(ctx, func(tx *sql.Tx) error {
		var user, current, previous, oldRotation string
		var rotated, expires int64
		var retry, revoked bool
		err := tx.QueryRowContext(ctx, "SELECT user_id,refresh_hash,previous_hash,rotation_id,rotated_at,previous_retry,expires,revoked FROM devices WHERE id=?", device).Scan(&user, &current, &previous, &oldRotation, &rotated, &retry, &expires, &revoked)
		if err != nil || revoked || expires <= time.Now().Unix() || !enabled(ctx, tx, user) {
			return ErrDenied
		}
		h := hash(secret)
		next := replacementRefresh(secret, rotation)
		switch {
		case h == current:
			if _, err := tx.ExecContext(ctx, "INSERT INTO spent_refresh(hash,device_id,expires) VALUES(?,?,?)", h, device, expires); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE devices SET refresh_hash=?,previous_hash=?,rotation_id=?,rotated_at=?,previous_retry=0 WHERE id=?", hash(next), h, rotation, time.Now().Unix(), device); err != nil {
				return err
			}
		case h == previous && oldRotation == rotation && time.Now().Unix() >= rotated && time.Now().Unix()-rotated <= 60 && !retry:
			if hash(next) != current {
				return ErrDenied
			}
			if _, err := tx.ExecContext(ctx, "UPDATE devices SET previous_retry=1 WHERE id=?", device); err != nil {
				return err
			}
		default:
			var one int
			if tx.QueryRowContext(ctx, "SELECT 1 FROM spent_refresh WHERE hash=? AND device_id=?", h, device).Scan(&one) == nil {
				if _, err := tx.ExecContext(ctx, "UPDATE devices SET revoked=1 WHERE id=?", device); err != nil {
					return err
				}
				replay = true
				return nil
			}
			return ErrDenied
		}
		var errAccess error
		result, errAccess = issueAccess(ctx, tx, registry.Credential{ID: device, Role: "client", User: user})
		if errAccess != nil {
			return errAccess
		}
		result.Refresh, result.Device = next, device
		return nil
	})
	if replay {
		s.revokeChanged()
		return Tokens{}, ErrDenied
	}
	return result, err
}

func AgentProof(origin, agent, nonce string) []byte {
	return []byte("tentaicle-agent-v1\n" + origin + "\n" + agent + "\n" + nonce)
}
func (s *Service) Challenge(ctx context.Context, agent string) (string, error) {
	nonce := randomToken()
	err := s.Store.transaction(ctx, func(tx *sql.Tx) error {
		if err := cleanup(ctx, tx); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM challenges").Scan(&count); err != nil {
			return err
		}
		if count >= 1024 {
			return ErrDenied
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO challenges(hash,agent_id,expires) VALUES(?,?,?)", hash(nonce), agent, time.Now().Add(time.Minute).Unix())
		return err
	})
	return nonce, err
}
func (s *Service) AgentToken(ctx context.Context, agent, nonce, signature string) (Tokens, error) {
	var result Tokens
	denied := false
	err := s.Store.transaction(ctx, func(tx *sql.Tx) error {
		var one int
		if tx.QueryRowContext(ctx, "SELECT 1 FROM challenges WHERE hash=? AND agent_id=? AND expires>?", hash(nonce), agent, time.Now().Unix()).Scan(&one) != nil {
			return ErrDenied
		}
		// Consume the challenge even on a bad signature, without trusting it.
		if _, err := tx.ExecContext(ctx, "DELETE FROM challenges WHERE hash=?", hash(nonce)); err != nil {
			return err
		}
		var user, name string
		var public []byte
		if tx.QueryRowContext(ctx, "SELECT user_id,name,public_key FROM agents WHERE id=? AND revoked=0", agent).Scan(&user, &name, &public) != nil {
			denied = true
			return nil
		}
		sig, err := base64.RawURLEncoding.DecodeString(signature)
		if err != nil || len(public) != ed25519.PublicKeySize || !ed25519.Verify(public, AgentProof(s.Origin, agent, nonce), sig) {
			denied = true
			return nil
		}
		result, err = issueAccess(ctx, tx, registry.Credential{ID: agent, User: user, Role: "agent", Machine: name})
		if errors.Is(err, ErrDenied) {
			denied = true
			return nil
		}
		return err
	})
	if denied {
		return Tokens{}, ErrDenied
	}
	return result, err
}

type ApprovalRequest struct {
	ApproverEmail string `json:"approver_email,omitempty"`
	Kind          string `json:"kind"`
	Name          string `json:"name"`
	PublicKey     []byte `json:"public_key,omitempty"`
	Replace       bool   `json:"replace,omitempty"`
}
type PendingApproval struct {
	PollToken string `json:"poll_token"`
	Code      string `json:"code"`
	URL       string `json:"url"`
	Expires   int64  `json:"expires_at"`
}
type approval struct {
	ApprovalRequest
	Hash, Code, User, Status string
	Expires                  int64
}

func (s *Service) CreateApproval(ctx context.Context, r ApprovalRequest) (PendingApproval, error) {
	if !validName(r.Name) || (r.Kind != "client" && r.Kind != "agent") || (r.Kind == "agent" && len(r.PublicKey) != ed25519.PublicKeySize) || (r.Kind == "client" && (len(r.PublicKey) != 0 || r.Replace || r.ApproverEmail != "")) {
		return PendingApproval{}, errors.New("invalid approval request")
	}
	if r.Kind == "agent" {
		email, err := normalizeEmail(r.ApproverEmail)
		if err != nil {
			return PendingApproval{}, errors.New("agent enrollment requires a valid approver email")
		}
		r.ApproverEmail = email
	}
	p := PendingApproval{PollToken: randomToken(), Code: strings.ToUpper(randomToken()[:8]), URL: s.Origin + "/v1/auth/approve", Expires: time.Now().Add(10 * time.Minute).Unix()}
	err := s.Store.transaction(ctx, func(tx *sql.Tx) error {
		if err := cleanup(ctx, tx); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM approvals").Scan(&count); err != nil {
			return err
		}
		if count >= 512 {
			return ErrDenied
		}
		public := r.PublicKey
		if public == nil {
			public = []byte{}
		}
		// Pin agents to the allow-list entry at creation. Unknown addresses get
		// the same public response, with no user who can redeem the code.
		_, err := tx.ExecContext(ctx, `INSERT INTO approvals
			(poll_hash,code,kind,name,public_key,replace_existing,expires,approver_email,user_id)
			VALUES(?,?,?,?,?,?,?,?,(SELECT id FROM users WHERE enabled=1 AND email=?))`,
			hash(p.PollToken), p.Code, r.Kind, r.Name, public, r.Replace, p.Expires, r.ApproverEmail, r.ApproverEmail)
		return err
	})
	return p, err
}
func readApproval(ctx context.Context, q queryer, column, value string) (approval, error) {
	a := approval{}
	err := q.QueryRowContext(ctx, "SELECT poll_hash,code,kind,name,public_key,replace_existing,expires,status,COALESCE(user_id,''),approver_email FROM approvals WHERE "+column+"=? AND expires>?", value, time.Now().Unix()).Scan(&a.Hash, &a.Code, &a.Kind, &a.Name, &a.PublicKey, &a.Replace, &a.Expires, &a.Status, &a.User, &a.ApproverEmail)
	if err != nil {
		return a, ErrDenied
	}
	return a, nil
}
func (s *Service) Approve(ctx context.Context, pollHash, user, oldAgent string) error {
	err := s.Store.transaction(ctx, func(tx *sql.Tx) error {
		if !enabled(ctx, tx, user) {
			return ErrDenied
		}
		a, err := readApproval(ctx, tx, "poll_hash", pollHash)
		if err != nil || a.Status != "pending" {
			return ErrDenied
		}
		if a.Kind == "agent" {
			if a.User != user {
				return ErrDenied
			}
			var current string
			err := tx.QueryRowContext(ctx, "SELECT id FROM agents WHERE user_id=? AND name=? AND revoked=0", user, a.Name).Scan(&current)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if current != oldAgent || (current != "" && !a.Replace) {
				return errors.New("machine name already enrolled or changed; request enrollment again")
			}
		}
		_, err = tx.ExecContext(ctx, "UPDATE approvals SET user_id=?,status='approved',expected_old=? WHERE poll_hash=?", user, oldAgent, pollHash)
		return err
	})
	return err
}
func (s *Service) Poll(ctx context.Context, secret string) (Tokens, string, error) {
	var result Tokens
	status := ""
	replaced := false
	err := s.Store.transaction(ctx, func(tx *sql.Tx) error {
		a, err := readApproval(ctx, tx, "poll_hash", hash(secret))
		if err != nil {
			return err
		}
		status = a.Status
		if a.Status == "pending" {
			return nil
		}
		if (a.Status != "approved" && a.Status != "complete") || !enabled(ctx, tx, a.User) {
			return ErrDenied
		}
		// A lost poll response can be retried until expiry. The initial refresh
		// secret is derived from the polling secret and never stored plaintext.
		if a.Status == "complete" {
			var id string
			if err := tx.QueryRowContext(ctx, "SELECT result_id FROM approvals WHERE poll_hash=?", a.Hash).Scan(&id); err != nil {
				return err
			}
			if a.Kind == "agent" {
				if !activeIdentity(ctx, tx, registry.Credential{ID: id, User: a.User, Role: "agent", Machine: a.Name}) {
					return ErrDenied
				}
				result = Tokens{Agent: id, User: a.User, Name: a.Name}
			} else {
				refresh := hash("tentaicle-login-v1\n" + secret)
				var current string
				if tx.QueryRowContext(ctx, "SELECT refresh_hash FROM devices WHERE id=?", id).Scan(&current) != nil || current != hash(refresh) {
					return ErrDenied
				}
				result, err = issueAccess(ctx, tx, registry.Credential{ID: id, User: a.User, Role: "client"})
				if err != nil {
					return err
				}
				result.Refresh, result.Device = refresh, id
			}
			status = "approved"
			return nil
		}
		id := randomToken()
		if a.Kind == "agent" {
			var expected, current string
			if err := tx.QueryRowContext(ctx, "SELECT expected_old FROM approvals WHERE poll_hash=?", a.Hash).Scan(&expected); err != nil {
				return err
			}
			err := tx.QueryRowContext(ctx, "SELECT id FROM agents WHERE user_id=? AND name=? AND revoked=0", a.User, a.Name).Scan(&current)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if current != expected {
				return ErrDenied
			}
			if current != "" {
				if !a.Replace {
					return ErrDenied
				}
				if _, err := tx.ExecContext(ctx, "UPDATE agents SET revoked=1 WHERE id=?", current); err != nil {
					return err
				}
				replaced = true
			}
			var count int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM agents WHERE user_id=? AND revoked=0", a.User).Scan(&count); err != nil {
				return err
			}
			if count >= 128 {
				return errors.New("machine limit reached")
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO agents(id,user_id,name,public_key) VALUES(?,?,?,?)", id, a.User, a.Name, a.PublicKey); err != nil {
				return errors.New("agent key or name is already enrolled")
			}
			result = Tokens{Agent: id, User: a.User, Name: a.Name}
		} else {
			var count int
			if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM devices WHERE user_id=? AND revoked=0 AND expires>?", a.User, time.Now().Unix()).Scan(&count); err != nil {
				return err
			}
			if count >= 64 {
				return errors.New("device limit reached; revoke an unused device")
			}
			refresh := hash("tentaicle-login-v1\n" + secret)
			if _, err := tx.ExecContext(ctx, "INSERT INTO devices(id,user_id,name,refresh_hash,expires) VALUES(?,?,?,?,?)", id, a.User, a.Name, hash(refresh), time.Now().Add(refreshLifetime).Unix()); err != nil {
				return err
			}
			result, err = issueAccess(ctx, tx, registry.Credential{ID: id, User: a.User, Role: "client"})
			if err != nil {
				return err
			}
			result.Device, result.Refresh = id, refresh
		}
		_, err = tx.ExecContext(ctx, "UPDATE approvals SET status='complete',result_id=? WHERE poll_hash=?", id, a.Hash)
		return err
	})
	if replaced && err == nil {
		s.revokeChanged()
	}
	return result, status, err
}
