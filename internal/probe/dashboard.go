package probe

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"github.com/thepaulm/tentaicle/internal/auth"
	"github.com/thepaulm/tentaicle/internal/registry"
	"github.com/thepaulm/tentaicle/internal/terminal"
)

// DashboardClient uses the same credentials, signaling and terminal client as tentaicle.
type DashboardClient struct {
	options registryOptions
	logger  *log.Logger
}

type MachineSessions struct {
	registry.Machine
	Sessions []registry.SessionSummary
	// A machine may stop reporting sessions between the list and inventory requests.
	InventoryUnavailable bool
}

func OpenDashboard(flags *flag.FlagSet, args []string) (*DashboardClient, error) {
	remote := addRemoteFlags(flags)
	if err := flags.Parse(args); err != nil {
		return nil, err
	}
	if flags.NArg() != 0 {
		return nil, errors.New("tentaicle-tui takes no positional arguments")
	}
	config, err := readUserConfig()
	if err != nil {
		return nil, err
	}
	if err := remote.applyConfig(flags, config); err != nil {
		return nil, err
	}
	account, err := auth.NewClient(remote.origin, remote.stateDir, "client", remote.ca)
	if err != nil {
		return nil, fmt.Errorf("open saved credentials (run tentaicle login first): %w", err)
	}
	return &DashboardClient{
		options: registryOptions{origin: account.Origin, account: account, relay: remote.relay, terminal: true},
		logger:  log.New(io.Discard, "", 0),
	}, nil
}

func (client *DashboardClient) Close() { client.options.account.Close() }

// Inventory reads presence and session metadata on a single authenticated socket.
func (client *DashboardClient) Inventory(ctx context.Context) ([]MachineSessions, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ws, ready, err := dialRegistry(ctx, client.options)
	if err != nil {
		return nil, err
	}
	defer ws.CloseNow()
	if ready.Machine != "" {
		return nil, errors.New("dashboard requires a client credential")
	}
	list, err := queryRegistry(ctx, ws, "list", "machines", "")
	if err != nil {
		return nil, err
	}
	inventory := make([]MachineSessions, 0, len(list.Machines))
	for _, machine := range list.Machines {
		entry := MachineSessions{Machine: machine}
		if machine.Online && machine.Mode == "terminal" {
			response, err := queryRegistry(ctx, ws, "session_inventory", "sessions", machine.Name)
			var signal *signalError
			switch {
			case err == nil:
				entry.Sessions = response.Sessions
			case errors.As(err, &signal) && signal.code == "machine_unavailable":
				entry.InventoryUnavailable = true
			default:
				return nil, fmt.Errorf("list sessions on %s: %w", machine.Name, err)
			}
		}
		inventory = append(inventory, entry)
	}
	return inventory, nil
}

func (client *DashboardClient) OpenSession(ctx context.Context, machine string, start terminal.Start, display terminal.Display) error {
	options := client.options
	start.Lang = os.Getenv("LANG")
	options.machine, options.request = machine, start
	options.terminalHandler = func(conn terminal.RemoteConnection, concurrent bool) error {
		var dial terminal.Reconnect
		if concurrent {
			dial = func(recovery context.Context) (terminal.RemoteConnection, error) {
				return redialTerminal(ctx, recovery, options, client.logger)
			}
		}
		return terminal.RunDisplay(ctx, conn, dial, start, display)
	}
	return runRegistryOnce(ctx, options, client.logger, nil, nil)
}

// TerminateSession uses the same authenticated request as tentaicle terminate.
func (client *DashboardClient) TerminateSession(ctx context.Context, machine, sessionID string) error {
	options := client.options
	options.machine = machine
	options.request = terminal.Start{Action: "terminate", Target: sessionID}
	return runRegistryOnce(ctx, options, client.logger, nil, nil)
}
