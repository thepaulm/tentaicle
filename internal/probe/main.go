// tentaicle-probe tests WebRTC messages with loopback or authenticated registry signaling.
package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pion/webrtc/v4"
)

const (
	maxMessage     = 16 * 1024
	maxSignal      = 1024 * 1024
	connectTimeout = 30 * time.Second
)

func Main(args []string) int {
	flags := flag.NewFlagSet("tentaicle-probe", flag.ContinueOnError)
	listen := flags.String("listen", "", "loopback signaling address, e.g. 127.0.0.1:8080")
	connect := flags.String("connect", "", "loopback signaling URL, e.g. http://127.0.0.1:8080")
	ice := flags.String("ice-server", "stun:127.0.0.1:3478", "STUN or TURN URL")
	relay := flags.Bool("relay-only", false, "require TURN relay candidates")
	registryURL := flags.String("registry", "", "HTTPS test registry origin")
	tokenFile := flags.String("token-file", "", "owner-only test credential file")
	caFile := flags.String("registry-ca", "", "optional PEM CA certificate for the registry")
	register := flags.String("register", "", "register as this credential's assigned machine")
	machine := flags.String("machine", "", "connect to this registered machine")
	machines := flags.Bool("machines", false, "list registered machines")
	jsonOutput := flags.Bool("json", false, "output machine listings as JSON")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	logger := log.New(os.Stderr, "", log.Ltime|log.Lmicroseconds)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var err error
	if *registryURL != "" {
		iceOverride := false
		flags.Visit(func(f *flag.Flag) {
			if f.Name == "ice-server" {
				iceOverride = true
			}
		})
		if iceOverride {
			err = errors.New("configure ICE on the registry; --ice-server is only for loopback mode")
		} else if *listen != "" || *connect != "" {
			err = errors.New("choose registry signaling or loopback signaling")
		} else {
			err = runRegistry(ctx, registryOptions{origin: *registryURL, tokenFile: *tokenFile, caFile: *caFile, register: *register, machine: *machine, machines: *machines, json: *jsonOutput, relay: *relay}, logger)
		}
	} else if *tokenFile != "" || *caFile != "" || *register != "" || *machine != "" || *machines || *jsonOutput {
		err = errors.New("registry options require --registry")
	} else {
		err = run(ctx, *listen, *connect, *ice, *relay, logger)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		logger.Printf("ERROR: %v", err)
		return 1
	}
	return 0
}

func run(ctx context.Context, listen, connect, ice string, relay bool, logger *log.Logger) error {
	if (listen == "") == (connect == "") {
		return errors.New("choose exactly one of --listen or --connect")
	}
	if relay && !strings.HasPrefix(ice, "turn:") && !strings.HasPrefix(ice, "turns:") {
		return errors.New("--relay-only requires a TURN URL")
	}
	config := webrtc.Configuration{ICEServers: []webrtc.ICEServer{{URLs: []string{ice}}}}
	if strings.HasPrefix(ice, "turn:") || strings.HasPrefix(ice, "turns:") {
		user, password := os.Getenv("TENTAICLE_PROBE_TURN_USER"), os.Getenv("TENTAICLE_PROBE_TURN_PASSWORD")
		if user == "" || password == "" {
			return errors.New("set TENTAICLE_PROBE_TURN_USER and TENTAICLE_PROBE_TURN_PASSWORD for TURN")
		}
		config.ICEServers[0].Username = user
		config.ICEServers[0].Credential = password
	}
	if relay {
		config.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	peer, err := newProbePeer(config, true, relay, logger)
	if err != nil {
		return err
	}
	pc, setup, ready, failures, reportError := peer.pc, peer.setup, peer.ready, peer.failures, peer.reportError
	defer peer.Close()
	negotiation := make(chan error, 1)
	setupCtx, cancelSetup := context.WithTimeout(ctx, connectTimeout)
	defer cancelSetup()
	if listen != "" {
		if err := requireLoopback(listen); err != nil {
			return err
		}
		listener, err := net.Listen("tcp", listen)
		if err != nil {
			return fmt.Errorf("listen for signaling: %w", err)
		}
		var mu sync.Mutex
		claimed := false
		mux := http.NewServeMux()
		mux.HandleFunc("POST /offer", func(w http.ResponseWriter, r *http.Request) {
			// Serialize one offer; malformed requests cannot mutate the peer.
			mu.Lock()
			defer mu.Unlock()
			if claimed {
				http.Error(w, "probe already has a peer", http.StatusConflict)
				return
			}
			var offer webrtc.SessionDescription
			r.Body = http.MaxBytesReader(w, r.Body, maxSignal)
			if err := json.NewDecoder(r.Body).Decode(&offer); err != nil || offer.Type != webrtc.SDPTypeOffer {
				http.Error(w, "invalid offer", http.StatusBadRequest)
				return
			}
			claimed = true
			answer, err := answerOffer(setupCtx, pc, offer)
			if err != nil {
				http.Error(w, "negotiation failed", http.StatusBadRequest)
				negotiation <- err
				return
			}
			w.Header().Set("Content-Type", "application/json")
			err = json.NewEncoder(w).Encode(answer)
			negotiation <- err
		})
		server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: connectTimeout, WriteTimeout: connectTimeout}
		defer server.Close()
		logger.Printf("signaling listening on http://%s; waiting up to 30s for the other peer", listener.Addr())
		go func() {
			if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				reportError(err)
			}
		}()
	} else {
		endpoint, err := url.Parse(connect)
		if err != nil || endpoint.Scheme != "http" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
			return errors.New("--connect must be a plain loopback HTTP origin")
		}
		if err := requireLoopback(endpoint.Host); err != nil {
			return err
		}
		dc, err := pc.CreateDataChannel("tentaicle-probe-v1", nil)
		if err != nil {
			return err
		}
		setup(dc)
		go func() { negotiation <- sendOffer(setupCtx, pc, strings.TrimRight(connect, "/")+"/offer") }()
	}
	select {
	case err := <-negotiation:
		if err != nil {
			return fmt.Errorf("signaling: %w", err)
		}
	case err := <-failures:
		return err
	case <-setupCtx.Done():
		return fmt.Errorf("signaling timed out or canceled: %w", setupCtx.Err())
	}
	var channel peerChannel
	select {
	case channel = <-ready:
	case err := <-failures:
		return err
	case <-setupCtx.Done():
		return fmt.Errorf("ICE connection timed out or canceled: %w", setupCtx.Err())
	}
	cancelSetup()
	return interact(ctx, channel.data, failures, logger)
}

func requireLoopback(address string) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("expected loopback IP:port: %w", err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("this unauthenticated probe only accepts numeric loopback IP addresses")
	}
	return nil
}

func localDescription(ctx context.Context, pc *webrtc.PeerConnection, description webrtc.SessionDescription) (*webrtc.SessionDescription, error) {
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(description); err != nil {
		return nil, err
	}
	select {
	case <-gathered:
		return pc.LocalDescription(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func answerOffer(ctx context.Context, pc *webrtc.PeerConnection, offer webrtc.SessionDescription) (*webrtc.SessionDescription, error) {
	if err := pc.SetRemoteDescription(offer); err != nil {
		return nil, err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return nil, err
	}
	return localDescription(ctx, pc, answer)
}

func sendOffer(ctx context.Context, pc *webrtc.PeerConnection, endpoint string) error {
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	description, err := localDescription(ctx, pc, offer)
	if err != nil {
		return err
	}
	body, err := json.Marshal(description)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: connectTimeout, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("signaling redirects are disabled") }}
	defer client.CloseIdleConnections()
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("signaling returned HTTP %d", response.StatusCode)
	}
	var answer webrtc.SessionDescription
	if err := json.NewDecoder(io.LimitReader(response.Body, maxSignal)).Decode(&answer); err != nil {
		return err
	}
	if answer.Type != webrtc.SDPTypeAnswer {
		return errors.New("expected SDP answer")
	}
	return pc.SetRemoteDescription(answer)
}
