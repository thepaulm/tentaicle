// Package auth implements browser-approved identities and revocable access.
package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrDenied       = errors.New("access denied")
	errInvalidEmail = errors.New("enter a valid email address")
	errAdminNeeded  = errors.New("administrator access required")
)

type Store struct{ db *sql.DB }
type queryer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func hash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func OpenStore(path string) (*Store, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("state database path must be absolute")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("state directory must have owner-only permissions (chmod 700)")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	info, err = f.Stat()
	f.Close()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("state database must be an owner-only regular file")
	}
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", u.String()+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	err = s.transaction(context.Background(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(schema); err != nil {
			return err
		}
		var version int
		if err := tx.QueryRow("SELECT version FROM schema_version").Scan(&version); err != nil {
			return err
		}
		switch version {
		case 1:
			if _, err := tx.Exec(`ALTER TABLE approvals ADD COLUMN approver_email TEXT NOT NULL DEFAULT '';
				DELETE FROM approvals WHERE kind='agent' AND status!='complete';`); err != nil {
				return err
			}
			fallthrough
		case 2:
			if _, err := tx.Exec(`ALTER TABLE users ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0 CHECK(is_admin IN (0,1));`); err != nil {
				return err
			}
			fallthrough
		case 3:
			_, err := tx.Exec(`ALTER TABLE agents ADD COLUMN last_seen INTEGER NOT NULL DEFAULT 0;
    ALTER TABLE connections ADD COLUMN signing_key TEXT NOT NULL DEFAULT '';
    CREATE TABLE access_events(time INTEGER NOT NULL, event TEXT NOT NULL, user_id TEXT NOT NULL, device_id TEXT NOT NULL, agent_id TEXT NOT NULL);
    CREATE INDEX access_event_time ON access_events(time);
    UPDATE schema_version SET version=4;`)
			return err
		case 4:
			return nil
		default:
			return errors.New("unsupported registry schema version")
		}
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}
func (s *Store) Close() error { return s.db.Close() }
func (s *Store) transaction(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

const schema = `
CREATE TABLE IF NOT EXISTS schema_version(version INTEGER NOT NULL);
INSERT INTO schema_version SELECT 1 WHERE NOT EXISTS (SELECT 1 FROM schema_version);
CREATE TABLE IF NOT EXISTS users(
 id TEXT PRIMARY KEY, email TEXT NOT NULL UNIQUE, issuer TEXT, subject TEXT,
 enabled INTEGER NOT NULL DEFAULT 1, UNIQUE(issuer,subject));
CREATE TABLE IF NOT EXISTS agents(
 id TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES users(id), name TEXT NOT NULL,
 public_key BLOB NOT NULL, revoked INTEGER NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX IF NOT EXISTS agent_name ON agents(user_id,name) WHERE revoked=0;
CREATE UNIQUE INDEX IF NOT EXISTS agent_key ON agents(public_key) WHERE revoked=0;
CREATE TABLE IF NOT EXISTS devices(
 id TEXT PRIMARY KEY, user_id TEXT NOT NULL REFERENCES users(id), name TEXT NOT NULL,
 refresh_hash TEXT NOT NULL, previous_hash TEXT NOT NULL DEFAULT '',
 rotation_id TEXT NOT NULL DEFAULT '', rotated_at INTEGER NOT NULL DEFAULT 0,
 previous_retry INTEGER NOT NULL DEFAULT 0, expires INTEGER NOT NULL, revoked INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS spent_refresh(
 hash TEXT PRIMARY KEY, device_id TEXT NOT NULL REFERENCES devices(id), expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS access_tokens(
 hash TEXT PRIMARY KEY, role TEXT NOT NULL, identity_id TEXT NOT NULL,
 user_id TEXT NOT NULL REFERENCES users(id), expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS approvals(
 poll_hash TEXT PRIMARY KEY, code TEXT NOT NULL UNIQUE, kind TEXT NOT NULL,
 name TEXT NOT NULL, public_key BLOB NOT NULL, replace_existing INTEGER NOT NULL,
 expires INTEGER NOT NULL, status TEXT NOT NULL DEFAULT 'pending', user_id TEXT,
 expected_old TEXT NOT NULL DEFAULT '', result_id TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS challenges(
 hash TEXT PRIMARY KEY, agent_id TEXT NOT NULL, expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS connections(
 id TEXT PRIMARY KEY, user_id TEXT NOT NULL, device_id TEXT NOT NULL,
 agent_id TEXT NOT NULL, fingerprint TEXT NOT NULL, expires INTEGER NOT NULL);
`

func enabled(ctx context.Context, q queryer, user string) bool {
	var one int
	return q.QueryRowContext(ctx, "SELECT 1 FROM users WHERE id=? AND enabled=1", user).Scan(&one) == nil
}

func normalizeEmail(email string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	a, err := mail.ParseAddress(email)
	if err != nil || a.Address != email || len(email) > 254 {
		return "", errInvalidEmail
	}
	return email, nil
}

func (s *Store) AddUser(ctx context.Context, email string) error {
	email, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	return addUser(ctx, s.db, email)
}

func addUser(ctx context.Context, q queryer, email string) error {
	_, err := q.ExecContext(ctx, "INSERT INTO users(id,email) VALUES(?,?) ON CONFLICT(email) DO UPDATE SET enabled=1", randomToken(), email)
	return err
}

func (s *Store) GrantAdmin(ctx context.Context, email string) error {
	email, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, "UPDATE users SET is_admin=1 WHERE email=? AND enabled=1", email)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("add the user before granting administrator access")
	}
	return nil
}

func (s *Store) inviteUser(ctx context.Context, token, email string) (string, error) {
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		identity, err := authenticate(ctx, tx, token)
		if err != nil || identity.Role != "client" {
			return ErrDenied
		}
		var admin bool
		if err := tx.QueryRowContext(ctx, "SELECT is_admin FROM users WHERE id=?", identity.User).Scan(&admin); err != nil {
			return err
		}
		if !admin {
			return errAdminNeeded
		}
		email, err = normalizeEmail(email)
		if err != nil {
			return err
		}
		return addUser(ctx, tx, email)
	})
	return email, err
}

func (s *Store) RemoveUser(ctx context.Context, user string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var id string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM users WHERE id=? OR email=?", user, strings.ToLower(user)).Scan(&id); err != nil {
			return errors.New("user not found")
		}
		for _, stmt := range []string{"UPDATE users SET enabled=0,is_admin=0 WHERE id=?", "UPDATE devices SET revoked=1 WHERE user_id=?", "UPDATE agents SET revoked=1 WHERE user_id=?"} {
			if _, err := tx.ExecContext(ctx, stmt, id); err != nil {
				return err
			}
		}
		return nil
	})
}

type User struct {
	ID, Email, Issuer, Subject string
	Enabled, Admin             bool
}

func (s *Store) Users(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id,email,COALESCE(issuer,''),COALESCE(subject,''),enabled,is_admin FROM users ORDER BY email")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []User{}
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Email, &u.Issuer, &u.Subject, &u.Enabled, &u.Admin); err != nil {
			return nil, err
		}
		result = append(result, u)
	}
	return result, rows.Err()
}

type GoogleIdentity struct {
	Issuer, Subject, Email string
	EmailVerified          bool
}

func (s *Store) acceptIdentity(ctx context.Context, identity GoogleIdentity) (string, error) {
	if identity.Issuer != "https://accounts.google.com" || identity.Subject == "" || len(identity.Subject) > 255 || !identity.EmailVerified {
		return "", ErrDenied
	}
	var id string
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		var active bool
		err := tx.QueryRowContext(ctx, "SELECT id,enabled FROM users WHERE issuer=? AND subject=?", identity.Issuer, identity.Subject).Scan(&id, &active)
		if err == nil {
			if !active {
				return ErrDenied
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Only an administrator-created, unbound entry may bind on first login.
		err = tx.QueryRowContext(ctx, "SELECT id FROM users WHERE email=? AND enabled=1 AND issuer IS NULL AND subject IS NULL", strings.ToLower(identity.Email)).Scan(&id)
		if err != nil {
			return ErrDenied
		}
		_, err = tx.ExecContext(ctx, "UPDATE users SET issuer=?,subject=? WHERE id=?", identity.Issuer, identity.Subject, id)
		return err
	})
	return id, err
}

func cleanup(ctx context.Context, q queryer) error {
	now := time.Now().Unix()
	for _, table := range []string{"access_tokens", "approvals", "challenges", "connections", "spent_refresh"} {
		if _, err := q.ExecContext(ctx, "DELETE FROM "+table+" WHERE expires<?", now); err != nil {
			return err
		}
	}
	return nil
}
