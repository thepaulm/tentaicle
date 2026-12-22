package probe

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"sync/atomic"

	"github.com/thepaulm/tentaicle/internal/transport"

	"github.com/pion/logging"
	"github.com/pion/webrtc/v4"
)

type peerChannel struct {
	path     string
	data     *webrtc.DataChannel
	terminal *transport.Channel
}

type probePeer struct {
	cancel      context.CancelFunc
	pc          *webrtc.PeerConnection
	setup       func(*webrtc.DataChannel)
	ready       chan peerChannel
	failures    chan error
	reportError func(error)
}

func newProbePeer(config webrtc.Configuration, loopback, relay bool, logger *log.Logger) (*probePeer, error) {
	return newPeer(context.Background(), config, loopback, relay, false, logger, 0)
}

func (p *probePeer) Close() { p.cancel(); p.pc.Close() }

func newPeer(ctx context.Context, config webrtc.Configuration, loopback, relay, terminalMode bool, logger *log.Logger, agentLevel logging.LogLevel) (*probePeer, error) {
	ctx, cancel := context.WithCancel(ctx)
	settings := webrtc.SettingEngine{}
	if agentLevel != 0 {
		settings.LoggerFactory = agentLoggerFactory{logger: logger, level: agentLevel}
	}
	settings.SetSCTPMaxReceiveBufferSize(256 * 1024)
	settings.SetSCTPMaxMessageSize(transport.MaxFrameSize)
	settings.SetIncludeLoopbackCandidate(true)
	if loopback {
		settings.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	}
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(config)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("create peer: %w", err)
	}
	ready := make(chan peerChannel, 1)
	failures := make(chan error, 1)
	reportError := func(err error) {
		select {
		case failures <- err:
		default:
		}
	}
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		diagnosticLogf(logger, agentLevel, logging.LogLevelDebug, "peer state: %s", state)
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateDisconnected {
			reportError(fmt.Errorf("peer %s", state))
		}
	})
	pc.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		if candidate != nil {
			diagnosticLogf(logger, agentLevel, logging.LogLevelDebug, "gathered %s candidate (%s)", candidate.Typ, candidate.Protocol)
		}
	})
	var channelSeen atomic.Bool
	setup := func(dc *webrtc.DataChannel) {
		expected := "tentaicle-probe-v1"
		if terminalMode {
			expected = "tentaicle-terminal-v1"
		}
		if !channelSeen.CompareAndSwap(false, true) || dc.Label() != expected || !dc.Ordered() || dc.MaxRetransmits() != nil || dc.MaxPacketLifeTime() != nil {
			reportError(errors.New("unexpected or unreliable application data channel"))
			return
		}
		var wire *transport.Channel
		if terminalMode {
			wire = transport.NewChannel(ctx, dc, reportError)
		}
		dc.OnOpen(func() {
			diagnosticLogf(logger, agentLevel, logging.LogLevelDebug, "data channel open: %s (reliable, ordered)", dc.Label())
			transport := pc.SCTP().Transport().ICETransport()
			pair, pairErr := transport.GetSelectedCandidatePair()
			if pairErr != nil || pair == nil {
				reportError(fmt.Errorf("selected ICE pair unavailable: %v", pairErr))
				return
			}
			path := "direct"
			if pair.Local.Typ == webrtc.ICECandidateTypeRelay || pair.Remote.Typ == webrtc.ICECandidateTypeRelay {
				path = "relayed"
			}
			diagnosticLogf(logger, agentLevel, logging.LogLevelDebug, "selected path: %s (local=%s remote=%s)", path, pair.Local.Typ, pair.Remote.Typ)
			if relay && path != "relayed" {
				reportError(errors.New("relay-only connection selected a direct path"))
				return
			}
			select {
			case ready <- peerChannel{data: dc, terminal: wire, path: path}:
			default:
			}
		})
		if !terminalMode {
			dc.OnMessage(func(message webrtc.DataChannelMessage) {
				if len(message.Data) > maxMessage {
					reportError(errors.New("peer exceeded 16 KiB message limit"))
					return
				}
				// Quote data so the probe cannot execute terminal control sequences.
				logger.Printf("received %d bytes: %q", len(message.Data), message.Data)
			})
		}

		dc.OnClose(func() {
			if wire != nil {
				wire.Close()
			}
			reportError(errors.New("peer closed the data channel"))
		})
		dc.OnError(reportError)
	}
	pc.OnDataChannel(setup)
	return &probePeer{cancel: cancel, pc: pc, setup: setup, ready: ready, failures: failures, reportError: reportError}, nil
}

func interact(ctx context.Context, dc *webrtc.DataChannel, failures <-chan error, logger *log.Logger) error {
	logger.Print("type a line and press Enter to send; /quit exits")
	input := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 1024), maxMessage+1)
		for scanner.Scan() {
			line := scanner.Text()
			if line == "/quit" {
				input <- nil
				return
			}
			if len(line) > maxMessage {
				input <- errors.New("input exceeds 16 KiB")
				return
			}
			if dc.BufferedAmount()+uint64(len(line)) > 64*1024 {
				logger.Print("send buffer full; line skipped")
				continue
			}
			if err := dc.SendText(line); err != nil {
				input <- err
				return
			}
			logger.Printf("sent %d bytes", len(line))
		}
		input <- scanner.Err()
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-input:
		return err
	case err := <-failures:
		return err
	}
}
