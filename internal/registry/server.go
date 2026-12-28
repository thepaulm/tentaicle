package registry

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type peer struct {
	identity   Credential
	queue      chan Message
	cancel     context.CancelFunc
	mode       string
	concurrent bool
	sessions   []SessionSummary
}

type connection struct {
	client, agent *peer
	requestID     string
	expires       time.Time
	answered      bool
	pathReported  bool
	grant         string
	keys          map[string]string
}

// Authority supplies persistent Google-approved identities. Test registries
// retain their separate, explicitly configured static-token path.
type Authority interface {
	Authenticate(context.Context, string) (Credential, error)
	Allowed(context.Context, Credential) bool
	Machines(context.Context, string) ([]Credential, error)
	KeySet() map[string]string
	NewConnection(context.Context, Credential, Credential, string, string) (string, error)
}

type Server struct {
	ctx                            context.Context
	credentials                    map[string]Credential
	ice                            ICEConfig
	mu                             sync.Mutex
	agents                         map[string]*peer
	connections                    map[string]*connection
	slots                          chan struct{}
	authority                      Authority
	attempts, relay, ended, denied atomic.Uint64
}

func NewAuthenticated(ctx context.Context, ice []ICEServer, authority Authority) (*Server, error) {
	return NewAuthenticatedWithICE(ctx, ICEConfig{Servers: ice}, authority)
}

func NewAuthenticatedWithICE(ctx context.Context, ice ICEConfig, authority Authority) (*Server, error) {
	if authority == nil {
		return nil, errors.New("authentication authority is required")
	}
	if err := ice.Check(); err != nil {
		return nil, err
	}
	return &Server{ctx: ctx, ice: ice, authority: authority, agents: make(map[string]*peer), connections: make(map[string]*connection), slots: make(chan struct{}, 128)}, nil
}

// SetICEServers updates the configuration advertised to new signaling peers.
func (s *Server) SetICEServers(ice []ICEServer) error {
	return s.SetICE(ICEConfig{Servers: ice})
}

func (s *Server) SetICE(ice ICEConfig) error {
	if err := ice.Check(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ice = ice
	return nil
}

// Revalidate closes revoked peers without waiting for the heartbeat. Heartbeat
// checks remain a fallback when administrators edit state in another process.
func (s *Server) Revalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.authority == nil {
		return
	}
	for _, p := range s.agents {
		if !s.authority.Allowed(s.ctx, p.identity) {
			p.cancel()
		}
	}
	for _, c := range s.connections {
		for _, p := range []*peer{c.client, c.agent} {
			if !s.authority.Allowed(s.ctx, p.identity) {
				p.cancel()
			}
		}
	}
}

func New(ctx context.Context, config Config) (*Server, error) {
	if err := CheckICEConfig(config); err != nil {
		return nil, err
	}
	if len(config.Credentials) == 0 || len(config.Credentials) > 256 {
		return nil, errors.New("configure between 1 and 256 test credentials")
	}
	s := &Server{ctx: ctx, credentials: make(map[string]Credential), ice: ICEConfig{Servers: config.ICEServers},
		agents: make(map[string]*peer), connections: make(map[string]*connection), slots: make(chan struct{}, 128)}
	machines := make(map[string]bool)
	for _, c := range config.Credentials {
		hash, err := hex.DecodeString(c.TokenHash)
		if err != nil || len(hash) != sha256.Size || !namePattern.MatchString(c.User) ||
			(c.Role != "client" && c.Role != "agent") ||
			(c.Role == "agent" && !namePattern.MatchString(c.Machine)) || (c.Role == "client" && c.Machine != "") {
			return nil, errors.New("invalid test credential configuration")
		}
		c.TokenHash = strings.ToLower(c.TokenHash)
		if _, exists := s.credentials[c.TokenHash]; exists {
			return nil, errors.New("duplicate credential hash")
		}
		if c.Role == "agent" {
			key := machineKey(c.User, c.Machine)
			if machines[key] {
				return nil, errors.New("duplicate machine credential")
			}
			machines[key] = true
		}
		s.credentials[c.TokenHash] = c
	}
	return s, nil
}

func machineKey(user, machine string) string { return user + "\x00" + machine }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		return
	}
	path := "/v1/probe/signal"
	if s.authority != nil {
		path = "/v1/signal"
	}
	if r.URL.Path != path || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	if r.URL.RawQuery != "" {
		http.Error(w, "query parameters are not supported", http.StatusBadRequest)
		return
	}
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, "Bearer ") || len(header) > 256 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	hash := sha256.Sum256([]byte(strings.TrimPrefix(header, "Bearer ")))
	identity, ok := s.credentials[hex.EncodeToString(hash[:])]
	if s.authority != nil {
		var err error
		identity, err = s.authority.Authenticate(r.Context(), strings.TrimPrefix(header, "Bearer "))
		ok = err == nil
	}
	if !ok {
		s.denied.Add(1)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		http.Error(w, "coordinator capacity reached", http.StatusServiceUnavailable)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(MaxMessage)
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	p := &peer{identity: identity, queue: make(chan Message, 8), cancel: cancel}
	p.mode = "messages"
	s.mu.Lock()
	if identity.Role == "agent" {
		key := machineKey(identity.User, identity.Machine)
		if previous := s.agents[key]; previous != nil {
			if s.authority == nil || previous.identity.ID != identity.ID {
				s.mu.Unlock()
				ws.Close(websocket.StatusPolicyViolation, "machine already registered")
				return
			}
			previous.cancel()
		}
		s.agents[key] = p
	}
	ready := Message{Type: "ready", Machine: identity.Machine, ICEServers: s.ice.forIdentity(identity, time.Now())}
	if s.authority != nil {
		ready.User, ready.Identity, ready.Keys = identity.User, identity.ID, s.authority.KeySet()
	}
	s.enqueue(p, ready)
	s.mu.Unlock()
	defer s.remove(p)
	s.recordSeen(ctx, p)
	go s.writeLoop(ctx, ws, p)
	for {
		var message Message
		if err := wsjson.Read(ctx, ws, &message); err != nil {
			return
		}
		if message.Version != Version || len(message.RequestID) == 0 || len(message.RequestID) > 64 || len(message.ConnectionID) > 64 {
			ws.Close(websocket.StatusPolicyViolation, "invalid protocol envelope")
			return
		}
		s.handle(p, message)
	}
}

// enqueue never blocks while holding the registry lock. A slow peer is removed
// instead of growing a signaling queue without a bound.
func (s *Server) enqueue(p *peer, m Message) {
	m.Version = Version
	select {
	case p.queue <- m:
	default:
		p.cancel()
	}
}

type Stats struct {
	OnlineAgents                     int
	Attempts, Relayed, Ended, Denied uint64
}

func (s *Server) Stats() Stats {
	s.mu.Lock()
	online := len(s.agents)
	s.mu.Unlock()
	return Stats{OnlineAgents: online, Attempts: s.attempts.Load(), Relayed: s.relay.Load(), Ended: s.ended.Load(), Denied: s.denied.Load()}
}

func (s *Server) recordSeen(ctx context.Context, p *peer) {
	if p.identity.Role != "agent" {
		return
	}
	if recorder, ok := s.authority.(interface {
		RecordAgentSeen(context.Context, Credential)
	}); ok {
		recorder.RecordAgentSeen(ctx, p.identity)
	}
}

func (s *Server) writeLoop(ctx context.Context, ws *websocket.Conn, p *peer) {
	defer p.cancel()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case message := <-p.queue:
			writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := wsjson.Write(writeCtx, ws, message)
			cancel()
			if err != nil {
				return
			}
		case <-ticker.C:
			if s.authority != nil && !s.authority.Allowed(ctx, p.identity) {
				return
			}
			s.expire()
			pingCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := ws.Ping(pingCtx)
			cancel()
			if err != nil {
				return
			}
			s.recordSeen(ctx, p)
		}
	}
}

func validSessions(sessions []SessionSummary) bool {
	if len(sessions) > 24 {
		return false
	}
	seen := make(map[string]bool, len(sessions))
	for _, session := range sessions {
		if !namePattern.MatchString(session.ID) || seen[session.ID] || session.Created.IsZero() ||
			session.Name != "" && !namePattern.MatchString(session.Name) {
			return false
		}
		switch session.State {
		case "attached remotely", "attached locally", "detached", "reconnecting remotely", "exited":
		default:
			return false
		}
		seen[session.ID] = true
	}
	return true
}

func validDescription(raw json.RawMessage, kind string) bool {
	var description struct {
		Type string `json:"type"`
		SDP  string `json:"sdp"`
	}
	return len(raw) <= MaxMessage/2 && json.Unmarshal(raw, &description) == nil && description.Type == kind && description.SDP != ""
}

func (s *Server) handle(p *peer, m Message) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reject := func(code string) {
		s.enqueue(p, Message{Type: "error", RequestID: m.RequestID, ConnectionID: m.ConnectionID, Code: code})
	}
	if s.authority != nil && !s.authority.Allowed(s.ctx, p.identity) {
		s.denied.Add(1)
		reject("forbidden")
		p.cancel()
		return
	}
	if m.Type == "register" && p.identity.Role == "agent" {
		if (m.Mode != "messages" && m.Mode != "terminal") || s.busy(p) {
			reject("invalid_mode")
			return
		}
		p.mode = m.Mode
		p.concurrent = s.authority != nil && m.Mode == "terminal" && m.Concurrent
		s.enqueue(p, Message{Type: "registered", RequestID: m.RequestID, Machine: p.identity.Machine, Mode: p.mode, Concurrent: p.concurrent})
		return
	}
	if m.Type == "sessions" && p.identity.Role == "agent" && p.concurrent {
		if !validSessions(m.Sessions) {
			reject("invalid_inventory")
			return
		}
		p.sessions = m.Sessions
		return
	}
	if m.Type == "list" && p.identity.Role == "client" {
		machines := make([]Machine, 0)
		credentials := []Credential{}
		if s.authority != nil {
			var err error
			credentials, err = s.authority.Machines(s.ctx, p.identity.User)
			if err != nil {
				reject("forbidden")
				return
			}
		} else {
			for _, c := range s.credentials {
				credentials = append(credentials, c)
			}
		}
		for _, credential := range credentials {
			if credential.Role != "agent" || credential.User != p.identity.User {
				continue
			}
			agent := s.agents[machineKey(credential.User, credential.Machine)]
			machine := Machine{ID: credential.ID, Name: credential.Machine, Online: agent != nil, Busy: s.busy(agent), LastSeen: credential.LastSeen}
			if agent != nil {
				machine.Mode = agent.mode
			}
			machines = append(machines, machine)
		}
		sort.Slice(machines, func(i, j int) bool { return machines[i].Name < machines[j].Name })
		s.enqueue(p, Message{Type: "machines", RequestID: m.RequestID, Machines: machines})
		return
	}
	if m.Type == "session_inventory" && p.identity.Role == "client" && s.authority != nil {
		agent := s.agents[machineKey(p.identity.User, m.Machine)]
		if agent == nil || !agent.concurrent {
			reject("machine_unavailable")
			return
		}
		s.enqueue(p, Message{Type: "sessions", RequestID: m.RequestID, Machine: m.Machine, Sessions: agent.sessions})
		return
	}
	if m.Type == "connect" && p.identity.Role == "client" {
		s.attempts.Add(1)
		if !namePattern.MatchString(m.Machine) || !validDescription(m.Description, "offer") {
			reject("invalid_offer")
			return
		}
		// Each authenticated client socket owns at most one connection.
		for _, c := range s.connections {
			if c.client == p {
				reject("already_connected")
				return
			}
		}
		agent := s.agents[machineKey(p.identity.User, m.Machine)]
		if agent == nil {
			reject("machine_unavailable")
			return
		}
		mode := m.Mode
		if mode == "" {
			mode = "messages"
		}
		if mode != agent.mode {
			reject("mode_mismatch")
			return
		}
		limit := 1
		if agent.concurrent {
			limit = 12
		}
		if s.connectionCount(agent) >= limit {
			reject("machine_busy")
			return
		}
		idBytes := make([]byte, 16)
		if _, err := rand.Read(idBytes); err != nil {
			reject("internal_error")
			return
		}
		id := hex.EncodeToString(idBytes)
		grant := ""
		var keys map[string]string
		if s.authority != nil {
			if mode != "terminal" {
				reject("invalid_mode")
				return
			}
			fingerprint, err := offerFingerprint(m.Description)
			if err != nil {
				reject("invalid_offer")
				return
			}
			grant, err = s.authority.NewConnection(s.ctx, p.identity, agent.identity, id, fingerprint)
			if err != nil {
				s.denied.Add(1)
				reject("forbidden")
				return
			}
			keys = s.authority.KeySet()
		}
		s.connections[id] = &connection{client: p, agent: agent, requestID: m.RequestID, expires: time.Now().Add(30 * time.Second), grant: grant, keys: keys}
		s.enqueue(agent, Message{Type: "offer", RequestID: m.RequestID, ConnectionID: id, Description: m.Description, Mode: mode, Grant: grant, Keys: keys, ICEServers: s.ice.forIdentity(agent.identity, time.Now())})
		return
	}
	if m.Type == "answer" && p.identity.Role == "agent" {
		c := s.connections[m.ConnectionID]
		if c == nil || c.agent != p || c.answered || time.Now().After(c.expires) {
			reject("invalid_connection")
			return
		}
		if !validDescription(m.Description, "answer") {
			reject("invalid_answer")
			return
		}
		c.answered = true
		s.enqueue(c.client, Message{Type: "answer", RequestID: c.requestID, ConnectionID: m.ConnectionID, Description: m.Description, Grant: c.grant, Concurrent: c.agent.concurrent, Keys: c.keys})
		return
	}
	if m.Type == "path" && p.identity.Role == "agent" && p.concurrent {
		c := s.connections[m.ConnectionID]
		if c != nil && c.agent == p && c.answered && !c.pathReported && (m.Path == "direct" || m.Path == "relayed") {
			c.pathReported = true
			if m.Path == "relayed" {
				s.relay.Add(1)
			}
		}
		return
	}
	if m.Type == "finish" && p.identity.Role == "agent" && p.concurrent {
		c := s.connections[m.ConnectionID]
		if c != nil && c.agent == p {
			delete(s.connections, m.ConnectionID)
			s.ended.Add(1)
			s.enqueue(c.client, Message{Type: "closed", ConnectionID: m.ConnectionID, Code: "peer_disconnected"})
		}
		return
	}
	reject("forbidden")
}

func offerFingerprint(raw json.RawMessage) (string, error) {
	var d struct {
		SDP string `json:"sdp"`
	}
	if json.Unmarshal(raw, &d) != nil {
		return "", errors.New("invalid SDP")
	}
	result := ""
	for _, line := range strings.Split(d.SDP, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "a=fingerprint:") {
			continue
		}
		parts := strings.Fields(strings.TrimPrefix(line, "a=fingerprint:"))
		if len(parts) != 2 || parts[0] != "sha-256" {
			return "", errors.New("SHA-256 DTLS fingerprint required")
		}
		value := strings.ToLower(strings.ReplaceAll(parts[1], ":", ""))
		decoded, err := hex.DecodeString(value)
		if err != nil || len(decoded) != sha256.Size || (result != "" && result != value) {
			return "", errors.New("ambiguous DTLS fingerprint")
		}
		result = value
	}
	if result == "" {
		return "", errors.New("missing DTLS fingerprint")
	}
	return result, nil
}

func (s *Server) busy(agent *peer) bool {
	return s.connectionCount(agent) != 0
}

func (s *Server) connectionCount(agent *peer) int {
	if agent == nil {
		return 0
	}
	count := 0
	for _, c := range s.connections {
		if c.agent == agent {
			count++
		}
	}
	return count
}

func (s *Server) remove(p *peer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.identity.Role == "agent" {
		key := machineKey(p.identity.User, p.identity.Machine)
		if s.agents[key] == p {
			delete(s.agents, key)
		}
	}
	for id, c := range s.connections {
		if c.client != p && c.agent != p {
			continue
		}
		other := c.agent
		if other == p {
			other = c.client
		}
		s.enqueue(other, Message{Type: "closed", ConnectionID: id, Code: "peer_disconnected"})
		delete(s.connections, id)
		s.ended.Add(1)
	}
}

func (s *Server) expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, c := range s.connections {
		if !c.answered && time.Now().After(c.expires) {
			for _, p := range []*peer{c.client, c.agent} {
				s.enqueue(p, Message{Type: "closed", ConnectionID: id, Code: "negotiation_timeout"})
			}
			delete(s.connections, id)
			s.ended.Add(1)
		}
	}
}

// CheckICEConfig rejects malformed ICE URLs before starting the coordinator.
func CheckICEConfig(config Config) error {
	if len(config.ICEServers) > 8 {
		return errors.New("at most eight ICE servers are supported")
	}
	for _, server := range config.ICEServers {
		if len(server.URLs) == 0 || len(server.URLs) > 8 {
			return errors.New("each ICE server needs 1 to 8 URLs")
		}
		for _, address := range server.URLs {
			if len(address) > 512 || strings.ContainsAny(address, "@ \t\r\n") || (!strings.HasPrefix(address, "stun:") && !strings.HasPrefix(address, "stuns:") && !strings.HasPrefix(address, "turn:") && !strings.HasPrefix(address, "turns:")) {
				return fmt.Errorf("invalid ICE server URL")
			}
			if (strings.HasPrefix(address, "turn:") || strings.HasPrefix(address, "turns:")) && (server.Username == "" || server.Credential == "") {
				return errors.New("TURN server requires username and credential")
			}
		}
	}
	return nil
}
