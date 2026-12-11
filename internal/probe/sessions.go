package probe

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"github.com/thepaulm/tentaicle/internal/auth"
	"github.com/thepaulm/tentaicle/internal/registry"
	"github.com/thepaulm/tentaicle/internal/terminal"
	"golang.org/x/term"
)

func printSessions(sessions []terminal.SessionInfo, jsonOutput bool) error {
	if jsonOutput {
		return json.NewEncoder(os.Stdout).Encode(sessions)
	}
	fmt.Println("ID\tNAME\tSTATE\tCREATED")
	for _, session := range sessions {
		fmt.Printf("%s\t%s\t%s\t%s\n", session.ID, session.Name, session.State, session.Created.Local().Format("2006-01-02 15:04:05 MST"))
	}
	return nil
}

func selectItem(labels []string, prompt string) (int, error) {
	for i, label := range labels {
		fmt.Fprintf(os.Stderr, "%d. %s\n", i+1, label)
	}
	fmt.Fprint(os.Stderr, prompt+" ")
	// Read only through the newline so the following PTY attachment keeps
	// any input typed after it.
	if _, err := fmt.Fscanln(bufio.NewReaderSize(singleByteInput{}, 16), &prompt); err != nil {
		return 0, err
	}
	choice, err := strconv.Atoi(prompt)
	if err != nil || choice < 1 || choice > len(labels) {
		return 0, errors.New("invalid selection")
	}
	return choice - 1, nil
}

type singleByteInput struct{}

func (singleByteInput) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return os.Stdin.Read(p[:1])
}

func chooseMachine(ctx context.Context, options registryOptions, logger *log.Logger) (string, error) {
	var machines []registry.Machine
	options.machines, options.machineResult = true, &machines
	if err := runRegistryOnce(ctx, options, logger, nil, nil); err != nil {
		return "", err
	}
	var online []string
	for _, machine := range machines {
		if machine.Online && machine.Mode == "terminal" {
			online = append(online, machine.Name)
		}
	}
	switch len(online) {
	case 0:
		return "", errors.New("no compatible machine is online")
	case 1:
		return online[0], nil
	}
	i, err := selectItem(online, "Machine?")
	if err != nil {
		return "", err
	}
	return online[i], nil
}

func chooseSession(ctx context.Context, options *registryOptions, logger *log.Logger) error {
	list := *options
	var sessions []terminal.SessionInfo
	list.request = terminal.Start{Action: "list"}
	list.sessionResult = &sessions
	if err := runRegistryOnce(ctx, list, logger, nil, nil); err != nil {
		return err
	}
	items := []string{"New session"}
	for _, session := range sessions {
		label := session.ID
		if session.Name != "" {
			label = session.Name
		}
		items = append(items, label+" ("+session.State+")")
	}
	if len(sessions) == 0 {
		options.request = terminal.Start{Action: "new"}
		return nil
	}
	i, err := selectItem(items, "Session?")
	if err != nil {
		return err
	}
	if i == 0 {
		options.request = terminal.Start{Action: "new"}
		return nil
	}
	selected := sessions[i-1]
	options.request = terminal.Start{Action: "attach", Target: selected.ID}
	if strings.HasPrefix(selected.State, "attached ") || selected.State == "reconnecting remotely" {
		if _, err := selectItem([]string{"Take over"}, "Confirm takeover (Ctrl-C to cancel)?"); err != nil {
			return err
		}
		options.request.Takeover = true
	}
	return nil
}

func interactive() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

func localCommand(ctx context.Context, dir string, start terminal.Start, jsonOutput bool) error {
	wire, closeConn, err := terminal.DialLocal(ctx, dir)
	if err != nil {
		return err
	}
	defer closeConn.Close()
	if start.Action == "list" || start.Action == "terminate" {
		sessions, err := terminal.RequestSessions(ctx, wire, start)
		if err != nil || start.Action == "terminate" {
			return err
		}
		return printSessions(sessions, jsonOutput)
	}
	return terminal.ClientSession(ctx, wire, os.Stdin, os.Stdout, start)
}

func doctor(ctx context.Context, options registryOptions, machine string, logger *log.Logger) error {
	enabled, err := logoutKillsProcesses(ctx)
	if enabled {
		fmt.Fprintln(os.Stderr, "logind KillUserProcesses=yes may stop the agent when you log out")
	}
	if err == nil {
		if dir, err := auth.DefaultAgentStateDir(""); err == nil {
			if err := agentStatus(ctx, dir, false); err != nil {
				return err
			}
		}
	}
	var machines []registry.Machine
	inventory := options
	inventory.machines, inventory.machineResult = true, &machines
	if err := runRegistryOnce(ctx, inventory, logger, nil, nil); err != nil {
		return fmt.Errorf("check coordinator and client authentication: %w", err)
	}
	fmt.Printf("Coordinator sign-in OK (%d machines)\n", len(machines))
	if machine == "" {
		fmt.Println("Supply a machine to test WebRTC connectivity.")
		return nil
	}
	options.machine = machine
	options.request = terminal.Start{Action: "list"}
	var sessions []terminal.SessionInfo
	options.sessionResult = &sessions
	if err := runRegistryOnce(ctx, options, logger, nil, nil); err != nil {
		return fmt.Errorf("check WebRTC connectivity: %w", err)
	}
	fmt.Printf("Authorized WebRTC connection to %s OK\n", machine)
	return nil
}
