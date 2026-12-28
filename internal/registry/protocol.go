// Package registry implements signaling for scoped-token tests and explicitly
// configured Google-approved identities. The two modes use separate endpoints
// and credential stores.
package registry

import (
	"encoding/json"
	"time"
)

const (
	Version    = 1
	MaxMessage = 128 * 1024
)

type ICEServer struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

type SessionSummary struct {
	ID      string    `json:"id"`
	Name    string    `json:"name,omitempty"`
	State   string    `json:"state"`
	Created time.Time `json:"created"`
}

type Machine struct {
	ID       string `json:"id,omitempty"`
	Name     string `json:"name"`
	Online   bool   `json:"online"`
	Busy     bool   `json:"busy"`
	Mode     string `json:"mode,omitempty"`
	LastSeen int64  `json:"last_seen,omitempty"`
}

type Message struct {
	Version      int               `json:"version"`
	Type         string            `json:"type"`
	RequestID    string            `json:"request_id,omitempty"`
	Machine      string            `json:"machine,omitempty"`
	ConnectionID string            `json:"connection_id,omitempty"`
	Description  json.RawMessage   `json:"description,omitempty"`
	Sessions     []SessionSummary  `json:"sessions,omitempty"`
	Machines     []Machine         `json:"machines,omitempty"`
	ICEServers   []ICEServer       `json:"ice_servers,omitempty"`
	Path         string            `json:"path,omitempty"`
	Code         string            `json:"code,omitempty"`
	Mode         string            `json:"mode,omitempty"`
	Concurrent   bool              `json:"concurrent,omitempty"`
	Grant        string            `json:"grant,omitempty"`
	User         string            `json:"user,omitempty"`
	Identity     string            `json:"identity,omitempty"`
	Keys         map[string]string `json:"keys,omitempty"`
}

// Credential stores a SHA-256 hash of a high-entropy test token, never the token.
// Agent credentials can only register their assigned machine and answer its offers.
type Credential struct {
	ID        string `json:"id,omitempty"`
	TokenHash string `json:"token_hash"`
	User      string `json:"user"`
	Role      string `json:"role"`
	Machine   string `json:"machine,omitempty"`
	LastSeen  int64  `json:"-"`
}

type Config struct {
	Credentials []Credential `json:"credentials"`
	ICEServers  []ICEServer  `json:"ice_servers"`
}
