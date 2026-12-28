package probe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"slices"
	"sync"

	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"
	"github.com/thepaulm/tentaicle/internal/auth"
	"github.com/thepaulm/tentaicle/internal/registry"
	"github.com/thepaulm/tentaicle/internal/terminal"
)

type registryOptions struct {
	origin, tokenFile, caFile string
	register, machine         string
	machines, json, relay     bool
	terminal                  bool
	program                   terminal.Program
	agentLogLevel             logging.LogLevel
	account                   *auth.Client
	stateDir                  string
	request                   terminal.Start
	chooseMachine             bool
	pickSession               bool
	machineResult             *[]registry.Machine
	sessionResult             *[]terminal.SessionInfo
	terminalHandler           func(terminal.RemoteConnection, bool) error
}

func runRegistry(ctx context.Context, options registryOptions, logger *log.Logger) error {
	if options.chooseMachine {
		machine, err := chooseMachine(ctx, options, logger)
		if err != nil {
			return err
		}
		options.machine, options.chooseMachine = machine, false
	}
	if options.pickSession {
		if err := chooseSession(ctx, &options, logger); err != nil {
			return err
		}
	}
	if !options.terminal || options.register == "" {
		return runRegistryOnce(ctx, options, logger, nil, nil)
	}
	if err := options.program.Validate(); err != nil {
		return err
	}
	ctx, shutdown := context.WithCancel(ctx)
	defer shutdown()
	host := terminal.NewHost(ctx, options.program)
	defer host.Close()
	if options.stateDir != "" {
		endpoint, err := terminal.ListenLocal(ctx, options.stateDir, host, shutdown)
		if err != nil {
			return err
		}
		defer endpoint.Close()
		notifyAgentReady()
	}
	registered := false
	delay := 100 * time.Millisecond
	for {
		err := runRegistryOnce(ctx, options, logger, host, func() {
			registered = true
			delay = 100 * time.Millisecond
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, registry.ErrUnauthorized) {
			if options.account != nil {
				return fmt.Errorf("registry rejected enrollment for %q. If the machine was removed or replaced, re-enroll it with tentaicle agent enroll --name %s --replace: %w", options.register, options.register, err)
			}
			return err
		}
		if !registered && options.account == nil {
			return err
		}
		var exit *terminal.ExitError
		if errors.As(err, &exit) {
			diagnosticLogf(logger, options.agentLogLevel, logging.LogLevelInfo, "program exited with status %d; agent is waiting for another client", exit.Code)
		} else if err != nil {
			diagnosticLogf(logger, options.agentLogLevel, logging.LogLevelWarn, "connection ended: %v; agent will register again", err)
		} else {
			diagnosticLogf(logger, options.agentLogLevel, logging.LogLevelInfo, "terminal connection ended; agent is waiting for another client")
		}
		// A new signaling socket releases the previous connection on existing
		// coordinators. Keep the Host (and its shell) across these registrations.
		timer := time.NewTimer(delay + rand.N(delay/2))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if err == nil || errors.As(err, &exit) {
			delay = 100 * time.Millisecond
		} else {
			delay = min(delay*2, 5*time.Second)
		}
	}
}

func dialRegistry(ctx context.Context, options registryOptions) (*websocket.Conn, registry.Message, error) {
	var ws *websocket.Conn
	var ready registry.Message
	var err error
	if options.account != nil {
		var access string
		access, err = options.account.Access(ctx)
		if errors.Is(err, auth.ErrDenied) {
			return nil, ready, registry.ErrUnauthorized
		}
		if err == nil {
			ws, ready, err = registry.DialAccess(ctx, options.origin, access, options.account.HTTP)
		}
	} else {
		ws, ready, err = registry.Dial(ctx, options.origin, options.tokenFile, options.caFile)
	}
	if err != nil {
		return nil, ready, err
	}
	if options.account != nil && (len(ready.Keys) == 0 || ready.Identity == "" || ready.User == "") {
		ws.CloseNow()
		return nil, ready, errors.New("registry did not provide authenticated identity and signing keys")
	}
	if options.account != nil {
		saved, err := auth.LoadState(options.account.Dir, options.account.Role)
		if err != nil {
			ws.CloseNow()
			return nil, ready, err
		}
		if saved.ID != ready.Identity || saved.User != ready.User {
			ws.CloseNow()
			return nil, ready, errors.New("registry identity does not match saved enrollment")
		}
	}
	return ws, ready, nil
}

func runRegistryOnce(ctx context.Context, options registryOptions, logger *log.Logger, host *terminal.Host, onRegistered func()) error {
	modes := 0
	if options.register != "" {
		modes++
	}
	if options.machine != "" {
		modes++
	}
	if options.machines {
		modes++
	}
	if modes != 1 || (options.tokenFile == "" && options.account == nil) {
		return errors.New("registry mode needs --token-file and exactly one of --register, --machine, or --machines")
	}
	if options.json && !options.machines && options.request.Action != "list" {
		return errors.New("--json is only supported with --machines")
	}
	if options.terminal && options.register != "" {
		if err := options.program.Validate(); err != nil {
			return err
		}
	}
	ws, ready, err := dialRegistry(ctx, options)
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	if options.register != "" && ready.Machine != options.register {
		return errors.New("agent credential is not assigned to the requested machine")
	}
	if options.register == "" && ready.Machine != "" {
		return errors.New("machine credentials cannot list or connect to other machines; use a client credential")
	}
	if options.machines {
		listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		message, err := queryRegistry(listCtx, ws, "list", "machines", "")
		if err != nil {
			return err
		}
		if options.machineResult != nil {
			*options.machineResult = message.Machines
			return nil
		}
		if options.json {
			if message.Machines == nil {
				message.Machines = []registry.Machine{}
			}
			return json.NewEncoder(os.Stdout).Encode(message.Machines)
		}
		fmt.Println("MACHINE\tSTATUS\tMODE\tLAST SEEN")
		for _, machine := range message.Machines {
			status := "offline"
			if machine.Online {
				status = "online"
			}
			if machine.Busy {
				status = "busy"
			}
			lastSeen := "-"
			if machine.LastSeen != 0 {
				lastSeen = time.Unix(machine.LastSeen, 0).Local().Format("2006-01-02 15:04:05 MST")
			}
			fmt.Printf("%s\t%s\t%s\t%s\n", machine.Name, status, machine.Mode, lastSeen)
		}
		return nil
	}
	var offer registry.Message
	if options.register != "" {
		if options.terminal {
			registerCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if err := writeSignal(registerCtx, ws, registry.Message{Type: "register", RequestID: "register", Mode: "terminal", Concurrent: options.account != nil}); err != nil {
				cancel()
				return err
			}
			registered, err := readSignal(registerCtx, ws)
			cancel()
			if err != nil {
				return err
			}
			if registered.Type != "registered" || registered.Mode != "terminal" {
				return errors.New("registry does not support terminal registration; update its binary")
			}
			if registered.Concurrent {
				diagnosticLogf(logger, options.agentLogLevel, logging.LogLevelInfo, "registered machine %q; waiting for clients", options.register)
				if onRegistered != nil {
					onRegistered()
				}
				return serveOffers(ctx, ws, ready, options, logger, host)
			}
		}
		diagnosticLogf(logger, options.agentLogLevel, logging.LogLevelInfo, "registered machine %q; waiting for a client", options.register)
		if onRegistered != nil {
			onRegistered()
		}
		offer, err = readSignal(ctx, ws)
		if err != nil {
			return err
		}
		if offer.Type != "offer" {
			return errors.New("expected a connection offer")
		}
		if options.terminal && offer.Mode != "terminal" {
			return errors.New("offer is not authorized for a terminal connection")
		}
	}
	return runPeer(ctx, ws, ready, offer, options, logger, host, true)
}

func runPeer(ctx context.Context, ws *websocket.Conn, ready, offer registry.Message, options registryOptions, logger *log.Logger, host *terminal.Host, readSignals bool) error {
	authorization := offer
	config := webrtc.Configuration{}
	ice := ready.ICEServers
	if len(offer.ICEServers) != 0 || len(offer.Keys) != 0 {
		ice = offer.ICEServers
	}
	for _, server := range ice {
		config.ICEServers = append(config.ICEServers, webrtc.ICEServer{URLs: server.URLs, Username: server.Username, Credential: server.Credential})
	}
	if options.relay {
		config.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	peer, err := newPeer(ctx, config, false, options.relay, options.terminal, logger, options.agentLogLevel)
	if err != nil {
		return err
	}
	defer peer.Close()
	setupCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if options.register != "" {
		var description webrtc.SessionDescription
		if err := json.Unmarshal(offer.Description, &description); err != nil {
			return errors.New("invalid offer description")
		}
		answer, err := answerOffer(setupCtx, peer.pc, description)
		if err != nil {
			return fmt.Errorf("answer connection: %w", err)
		}
		payload, err := json.Marshal(answer)
		if err != nil {
			return err
		}
		if err := writeSignal(setupCtx, ws, registry.Message{Type: "answer", RequestID: offer.RequestID, ConnectionID: offer.ConnectionID, Description: payload}); err != nil {
			return err
		}
	} else {
		label := "tentaicle-probe-v1"
		if options.terminal {
			label = "tentaicle-terminal-v1"
		}
		dc, err := peer.pc.CreateDataChannel(label, nil)
		if err != nil {
			return err
		}
		peer.setup(dc)
		offerDescription, err := peer.pc.CreateOffer(nil)
		if err != nil {
			return err
		}
		description, err := localDescription(setupCtx, peer.pc, offerDescription)
		if err != nil {
			return err
		}
		payload, err := json.Marshal(description)
		if err != nil {
			return err
		}
		mode := "messages"
		if options.terminal {
			mode = "terminal"
		}
		if err := writeSignal(setupCtx, ws, registry.Message{Type: "connect", RequestID: "connect", Machine: options.machine, Description: payload, Mode: mode}); err != nil {
			return err
		}
		answer, err := readSignal(setupCtx, ws)
		if err != nil {
			return err
		}
		if answer.Type != "answer" {
			return errors.New("expected a connection answer")
		}
		authorization = answer
		var remote webrtc.SessionDescription
		if err := json.Unmarshal(answer.Description, &remote); err != nil {
			return errors.New("invalid answer description")
		}
		if err := peer.pc.SetRemoteDescription(remote); err != nil {
			return err
		}
	}
	// Keep reading after negotiation so WebSocket pings maintain registry presence.
	// Losing the coordinator ends the attachment but preserves an agent-owned PTY.
	if readSignals {
		go func() {
			for {
				message, err := readSignal(ctx, ws)
				if err != nil {
					peer.reportError(err)
					return
				}
				if message.Type != "ready" {
					peer.reportError(errors.New("unexpected registry message"))
					return
				}
			}
		}()
	}
	select {
	case channel := <-peer.ready:
		cancel()
		if !options.terminal {
			return interact(ctx, channel.data, peer.failures, logger)
		}
		if channel.terminal == nil {
			return errors.New("terminal channel was not initialized")
		}
		sessionCtx, stop := context.WithCancelCause(ctx)
		defer stop(nil)
		go func(failureCtx context.Context) {
			select {
			case err := <-peer.failures:
				stop(err)
			case <-failureCtx.Done():
			}
		}(sessionCtx)
		var wire terminal.Wire = channel.terminal
		var device string
		keys := authorization.Keys
		if len(keys) == 0 {
			keys = ready.Keys
		}
		if options.account != nil {
			if options.register != "" {
				certificate := peer.pc.SCTP().Transport().GetRemoteCertificate()
				if len(certificate) == 0 {
					return errors.New("remote DTLS certificate unavailable")
				}
				sum := sha256.Sum256(certificate)
				var finish context.CancelFunc
				sessionCtx, wire, finish, err = auth.AuthorizeAgent(sessionCtx, wire, authorization.Grant, keys, options.origin, ready.User, ready.Identity, authorization.ConnectionID, hex.EncodeToString(sum[:]))
				if err != nil {
					return err
				}
				defer finish()
				grant, verifyErr := auth.VerifyGrant(authorization.Grant, keys, options.origin)
				if verifyErr != nil {
					return verifyErr
				}
				device = grant.Device
			} else {
				grant, verifyErr := auth.VerifyGrant(authorization.Grant, keys, options.origin)
				if verifyErr != nil || grant.Kind != "grant" || grant.User != ready.User || grant.Device != ready.Identity || grant.Connection != authorization.ConnectionID {
					return auth.ErrDenied
				}
				if err := auth.AuthorizeClient(sessionCtx, wire, authorization.Grant); err != nil {
					return err
				}
				go func() {
					if err := options.account.RenewConnection(sessionCtx, wire, grant, keys); err != nil {
						stop(err)
					}
				}()
			}
		}
		if options.register != "" {
			if !readSignals {
				if err := writeSignal(sessionCtx, ws, registry.Message{Type: "path", RequestID: offer.RequestID, ConnectionID: offer.ConnectionID, Path: channel.path}); err != nil {
					return err
				}
			}
			diagnosticLogf(logger, options.agentLogLevel, logging.LogLevelInfo, "authenticated terminal connection; attaching configured program")
			if host != nil {
				err = host.AttachDevice(sessionCtx, wire, device)
			} else {
				err = terminal.Serve(sessionCtx, wire, options.program)
			}
		} else {
			closePeer := sync.OnceFunc(func() {
				stop(nil)
				_ = ws.CloseNow()
				peer.Close()
			})
			connection := terminal.RemoteConnection{Context: sessionCtx, Wire: wire, Close: closePeer}
			if options.terminalHandler != nil {
				return options.terminalHandler(connection, authorization.Concurrent)
			}
			if options.request.Action == "exec" {
				code, err := terminal.RunExec(sessionCtx, wire, options.request, os.Stdin, os.Stdout, os.Stderr)
				if err == nil && code != 0 {
					err = &terminal.ExitError{Code: code}
				}
				return err
			}
			if options.request.Action == "list" || options.request.Action == "terminate" {
				sessions, reqErr := terminal.RequestSessions(sessionCtx, wire, options.request)
				if reqErr != nil {
					return reqErr
				}
				if options.request.Action == "list" {
					if options.sessionResult != nil {
						*options.sessionResult = sessions
						return nil
					}
					return printSessions(sessions, options.json)
				}
				return nil
			}
			logger.Print("terminal connected; Ctrl-B then d disconnects, Ctrl-B then r redraws")
			if authorization.Concurrent && options.account != nil {
				dial := func(recovery context.Context) (terminal.RemoteConnection, error) {
					return redialTerminal(ctx, recovery, options, logger)
				}
				err = terminal.ReconnectingClient(ctx, connection, dial, os.Stdin, os.Stdout, options.request)
			} else {
				err = terminal.ClientSession(sessionCtx, wire, os.Stdin, os.Stdout, options.request)
			}
		}
		if errors.Is(err, context.Canceled) && context.Cause(sessionCtx) != nil {
			return context.Cause(sessionCtx)
		}
		return err
	case err := <-peer.failures:
		return err
	case <-setupCtx.Done():
		return fmt.Errorf("connection timed out or canceled: %w", setupCtx.Err())
	}
}

func redialTerminal(parent, attempt context.Context, options registryOptions, logger *log.Logger) (terminal.RemoteConnection, error) {
	ctx, cancel := context.WithCancel(parent)
	ready := make(chan terminal.RemoteConnection)
	failed := make(chan error, 1)
	options.terminalHandler = func(connection terminal.RemoteConnection, concurrent bool) error {
		if !concurrent {
			return errors.New("agent no longer supports terminal recovery")
		}
		finish := connection.Close
		connection.Close = func() { cancel(); finish() }
		select {
		case ready <- connection:
		case <-ctx.Done():
			return ctx.Err()
		}
		<-connection.Context.Done()
		return context.Cause(connection.Context)
	}
	go func() { failed <- runRegistryOnce(ctx, options, logger, nil, nil) }()
	select {
	case connection := <-ready:
		return connection, nil
	case err := <-failed:
		cancel()
		var signal *signalError
		if errors.Is(err, registry.ErrUnauthorized) || errors.Is(err, auth.ErrDenied) ||
			errors.As(err, &signal) && signal.code == "forbidden" {
			return terminal.EndReconnect(err)
		}
		return terminal.RemoteConnection{}, err
	case <-attempt.Done():
		cancel()
		return terminal.RemoteConnection{}, attempt.Err()
	}
}

func serveOffers(ctx context.Context, ws *websocket.Conn, ready registry.Message, options registryOptions, logger *log.Logger, host *terminal.Host) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	workers.Go(func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		var previous []terminal.SessionInfo
		for ctx.Err() == nil {
			sessions := host.Sessions()
			if !slices.Equal(sessions, previous) {
				metadata := make([]registry.SessionSummary, 0, len(sessions))
				for _, session := range sessions {
					metadata = append(metadata, registry.SessionSummary{
						ID: session.ID, Name: session.Name, State: session.State, Created: session.Created,
					})
				}
				if err := writeSignal(ctx, ws, registry.Message{Type: "sessions", RequestID: "inventory", Sessions: metadata}); err != nil {
					cancel()
					return
				}
				previous = sessions
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	var activeMu sync.Mutex
	active := make(map[string]context.CancelFunc)
	for {
		var message registry.Message
		if err := wsjson.Read(ctx, ws, &message); err != nil {
			return fmt.Errorf("registry signaling disconnected: %w", err)
		}
		if message.Version != registry.Version {
			return errors.New("unsupported registry protocol")
		}
		switch message.Type {
		case "offer":
			if message.Mode != "terminal" || message.ConnectionID == "" {
				return errors.New("invalid terminal offer")
			}
			activeMu.Lock()
			if active[message.ConnectionID] != nil || len(active) >= 12 {
				activeMu.Unlock()
				return errors.New("invalid number of terminal offers")
			}
			peerCtx, stop := context.WithCancel(ctx)
			active[message.ConnectionID] = stop
			activeMu.Unlock()
			workers.Go(func() {
				defer stop()
				if err := runPeer(peerCtx, ws, ready, message, options, logger, host, false); err != nil && !errors.Is(err, context.Canceled) {
					// Terminal bytes and authorization material stay out of agent logs.
					diagnosticLogf(logger, options.agentLogLevel, logging.LogLevelWarn, "terminal connection ended: %v", err)
				}
				activeMu.Lock()
				delete(active, message.ConnectionID)
				activeMu.Unlock()
				if ctx.Err() == nil {
					if err := writeSignal(ctx, ws, registry.Message{Type: "finish", RequestID: message.RequestID, ConnectionID: message.ConnectionID}); err != nil {
						cancel()
					}
				}
			})
		case "closed", "error":
			activeMu.Lock()
			stop := active[message.ConnectionID]
			activeMu.Unlock()
			if stop != nil {
				stop()
			}
		default:
			return errors.New("unexpected registry message")
		}
	}
}

// queryRegistry uses a socket with no other requests in flight.
func queryRegistry(ctx context.Context, ws *websocket.Conn, action, response, machine string) (registry.Message, error) {
	if err := writeSignal(ctx, ws, registry.Message{Type: action, RequestID: action, Machine: machine}); err != nil {
		return registry.Message{}, err
	}
	message, err := readSignal(ctx, ws)
	if err != nil {
		return message, err
	}
	if message.Type != response || message.RequestID != action || message.Machine != machine {
		return message, fmt.Errorf("unexpected registry response to %s", action)
	}
	return message, nil
}

func writeSignal(ctx context.Context, ws *websocket.Conn, message registry.Message) error {
	message.Version = registry.Version
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := wsjson.Write(writeCtx, ws, message); err != nil {
		return errors.New("registry signaling write failed")
	}
	return nil
}

func readSignal(ctx context.Context, ws *websocket.Conn) (registry.Message, error) {
	var message registry.Message
	if err := wsjson.Read(ctx, ws, &message); err != nil {
		if ctx.Err() != nil {
			return message, ctx.Err()
		}
		return message, errors.New("registry signaling disconnected")
	}
	if message.Version != registry.Version {
		return message, errors.New("unsupported registry protocol")
	}
	if message.Type == "error" || message.Type == "closed" {
		return message, &signalError{code: message.Code}
	}
	return message, nil
}

type signalError struct{ code string }

func (e *signalError) Error() string { return "registry: " + e.code }
