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
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type peer struct {
	identity Credential
	queue    chan Message
	cancel   context.CancelFunc
	mode     string
}

type connection struct {
	client, agent *peer
	requestID     string
	expires       time.Time
	answered      bool
}

type Server struct {
	ctx         context.Context
	credentials map[string]Credential
	ice         []ICEServer
	mu          sync.Mutex
	agents      map[string]*peer
	connections map[string]*connection
	slots       chan struct{}
}

func New(ctx context.Context, config Config) (*Server, error) {
	if err := CheckICEConfig(config); err != nil {
		return nil, err
	}
	if len(config.Credentials) == 0 || len(config.Credentials) > 256 {
		return nil, errors.New("configure between 1 and 256 test credentials")
	}
	s := &Server{ctx: ctx, credentials: make(map[string]Credential), ice: config.ICEServers,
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
	if r.URL.Path != "/v1/probe/signal" || r.Method != http.MethodGet {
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
	if !ok {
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
		if s.agents[key] != nil {
			s.mu.Unlock()
			ws.Close(websocket.StatusPolicyViolation, "machine already registered")
			return
		}
		s.agents[key] = p
	}
	s.enqueue(p, Message{Type: "ready", Machine: identity.Machine, ICEServers: s.ice})
	s.mu.Unlock()
	defer s.remove(p)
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
			s.expire()
			pingCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := ws.Ping(pingCtx)
			cancel()
			if err != nil {
				return
			}
		}
	}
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
	if m.Type == "register" && p.identity.Role == "agent" {
		if (m.Mode != "messages" && m.Mode != "terminal") || s.busy(p) {
			reject("invalid_mode")
			return
		}
		p.mode = m.Mode
		s.enqueue(p, Message{Type: "registered", RequestID: m.RequestID, Machine: p.identity.Machine, Mode: p.mode})
		return
	}
	if m.Type == "list" && p.identity.Role == "client" {
		machines := make([]Machine, 0)
		for _, credential := range s.credentials {
			if credential.Role != "agent" || credential.User != p.identity.User {
				continue
			}
			agent := s.agents[machineKey(credential.User, credential.Machine)]
			mode := ""
			if agent != nil {
				mode = agent.mode
			}
			machines = append(machines, Machine{Name: credential.Machine, Online: agent != nil, Busy: s.busy(agent), Mode: mode})
		}
		sort.Slice(machines, func(i, j int) bool { return machines[i].Name < machines[j].Name })
		s.enqueue(p, Message{Type: "machines", RequestID: m.RequestID, Machines: machines})
		return
	}
	if m.Type == "connect" && p.identity.Role == "client" {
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
		if s.busy(agent) {
			reject("machine_busy")
			return
		}
		idBytes := make([]byte, 16)
		if _, err := rand.Read(idBytes); err != nil {
			reject("internal_error")
			return
		}
		id := hex.EncodeToString(idBytes)
		s.connections[id] = &connection{client: p, agent: agent, requestID: m.RequestID, expires: time.Now().Add(30 * time.Second)}
		s.enqueue(agent, Message{Type: "offer", RequestID: m.RequestID, ConnectionID: id, Description: m.Description, Mode: mode})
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
		s.enqueue(c.client, Message{Type: "answer", RequestID: c.requestID, ConnectionID: m.ConnectionID, Description: m.Description})
		return
	}
	reject("forbidden")
}

func (s *Server) busy(agent *peer) bool {
	if agent == nil {
		return false
	}
	for _, c := range s.connections {
		if c.agent == agent {
			return true
		}
	}
	return false
}

func (s *Server) remove(p *peer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.identity.Role == "agent" {
		delete(s.agents, machineKey(p.identity.User, p.identity.Machine))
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
