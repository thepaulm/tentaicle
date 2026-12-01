package probe

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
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
	account                   *auth.Client
}

func runRegistry(ctx context.Context, options registryOptions, logger *log.Logger) error {
	if !options.terminal || options.register == "" {
		return runRegistryOnce(ctx, options, logger, nil, nil)
	}
	if err := options.program.Validate(); err != nil {
		return err
	}
	host := terminal.NewHost(ctx, options.program)
	defer host.Close()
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
		if !registered || errors.Is(err, registry.ErrUnauthorized) {
			return err
		}
		var exit *terminal.ExitError
		if errors.As(err, &exit) {
			logger.Printf("program exited with status %d; agent is waiting for another client", exit.Code)
		} else if err != nil {
			logger.Printf("connection ended: %v; agent will register again", err)
		} else {
			logger.Print("terminal connection ended; agent is waiting for another client")
		}
		// A new signaling socket releases the previous connection on existing
		// coordinators. Keep the Host (and its shell) across these registrations.
		timer := time.NewTimer(delay)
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
	if options.json && !options.machines {
		return errors.New("--json is only supported with --machines")
	}
	if options.terminal && options.register != "" {
		if err := options.program.Validate(); err != nil {
			return err
		}
	}
	var ws *websocket.Conn
	var ready registry.Message
	var err error
	if options.account != nil {
		var access string
		access, err = options.account.Access(ctx)
		if errors.Is(err, auth.ErrDenied) {
			return registry.ErrUnauthorized
		}
		if err == nil {
			ws, ready, err = registry.DialAccess(ctx, options.origin, access, options.account.HTTP)
		}
	} else {
		ws, ready, err = registry.Dial(ctx, options.origin, options.tokenFile, options.caFile)
	}
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	if options.account != nil && (len(ready.Keys) == 0 || ready.Identity == "" || ready.User == "") {
		return errors.New("registry did not provide authenticated identity and signing keys")
	}
	if options.account != nil {
		saved, err := auth.LoadState(options.account.Dir, options.account.Role)
		if err != nil {
			return err
		}
		if saved.ID != ready.Identity || saved.User != ready.User {
			return errors.New("registry identity does not match saved enrollment")
		}
	}
	if options.register != "" && ready.Machine != options.register {
		return errors.New("agent credential is not assigned to the requested machine")
	}
	if options.register == "" && ready.Machine != "" {
		return errors.New("machine credentials cannot list or connect to other machines; use a client credential")
	}
	if options.machines {
		listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := writeSignal(listCtx, ws, registry.Message{Type: "list", RequestID: "list"}); err != nil {
			return err
		}
		message, err := readSignal(listCtx, ws)
		if err != nil {
			return err
		}
		if message.Type != "machines" {
			return errors.New("expected machine inventory")
		}
		if options.json {
			return json.NewEncoder(os.Stdout).Encode(message.Machines)
		}
		fmt.Println("MACHINE\tSTATUS\tMODE")
		for _, machine := range message.Machines {
			status := "offline"
			if machine.Online {
				status = "online"
			}
			if machine.Busy {
				status = "busy"
			}
			fmt.Printf("%s\t%s\t%s\n", machine.Name, status, machine.Mode)
		}
		return nil
	}
	var offer registry.Message
	var authorization registry.Message
	if options.register != "" {
		if options.terminal {
			registerCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if err := writeSignal(registerCtx, ws, registry.Message{Type: "register", RequestID: "register", Mode: "terminal"}); err != nil {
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
		}
		logger.Printf("registered machine %q; waiting for a client", options.register)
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
		authorization = offer
	}
	config := webrtc.Configuration{}
	for _, server := range ready.ICEServers {
		config.ICEServers = append(config.ICEServers, webrtc.ICEServer{URLs: server.URLs, Username: server.Username, Credential: server.Credential})
	}
	if options.relay {
		config.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	peer, err := newPeer(ctx, config, false, options.relay, options.terminal, logger)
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
		if options.account != nil {
			if options.register != "" {
				certificate := peer.pc.SCTP().Transport().GetRemoteCertificate()
				if len(certificate) == 0 {
					return errors.New("remote DTLS certificate unavailable")
				}
				sum := sha256.Sum256(certificate)
				var finish context.CancelFunc
				sessionCtx, wire, finish, err = auth.AuthorizeAgent(sessionCtx, wire, authorization.Grant, ready.Keys, options.origin, ready.User, ready.Identity, authorization.ConnectionID, hex.EncodeToString(sum[:]))
				if err != nil {
					return err
				}
				defer finish()
			} else {
				grant, verifyErr := auth.VerifyGrant(authorization.Grant, ready.Keys, options.origin)
				if verifyErr != nil || grant.Kind != "grant" || grant.User != ready.User || grant.Device != ready.Identity || grant.Connection != authorization.ConnectionID {
					return auth.ErrDenied
				}
				if err := auth.AuthorizeClient(sessionCtx, wire, authorization.Grant); err != nil {
					return err
				}
				go func() {
					if err := options.account.RenewConnection(sessionCtx, wire, grant, ready.Keys); err != nil {
						stop(err)
					}
				}()
			}
		}
		if options.register != "" {
			logger.Print("authenticated terminal connection; attaching configured program")
			if host != nil {
				err = host.Attach(sessionCtx, wire)
			} else {
				err = terminal.Serve(sessionCtx, wire, options.program)
			}
		} else {
			logger.Print("terminal connected; Ctrl-B then d disconnects, Ctrl-B then r redraws")
			err = terminal.Client(sessionCtx, wire, os.Stdin, os.Stdout)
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
		return message, fmt.Errorf("registry: %s", message.Code)
	}
	return message, nil
}
