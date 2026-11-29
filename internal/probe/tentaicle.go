package probe

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/thepaulm/tentaicle/internal/terminal"
)

// Tentaicle is the foreground terminal client/agent CLI. Authentication and
// discovery currently use the test registry's scoped token files.
func Tentaicle(args []string) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(os.Stderr, "usage: tentaicle agent run [flags] -- [program arguments]\n       tentaicle connect [flags] <machine>\n       tentaicle machines [flags]\n\nagent flags: --name <machine> --program <executable>\nshared flags: --registry <https-origin> --token-file <file> --registry-ca <file>")
		if len(args) == 0 {
			return 1
		}
		return 0
	}
	command := args[0]
	if command == "agent" {
		if len(args) < 2 || args[1] != "run" {
			fmt.Fprintln(os.Stderr, "usage: tentaicle agent run [flags] -- [program arguments]")
			return 1
		}
		args = args[2:]
	} else {
		args = args[1:]
	}
	if command != "agent" && command != "connect" && command != "machines" {
		fmt.Fprintln(os.Stderr, "unknown tentaicle command")
		return 1
	}
	flags := flag.NewFlagSet("tentaicle "+command, flag.ContinueOnError)
	origin := flags.String("registry", os.Getenv("TENTAICLE_REGISTRY_URL"), "HTTPS registry origin")
	token := flags.String("token-file", os.Getenv("TENTAICLE_TOKEN_FILE"), "owner-only client or agent credential file")
	ca := flags.String("registry-ca", os.Getenv("TENTAICLE_REGISTRY_CA"), "optional registry CA PEM file")
	relay := flags.Bool("relay-only", false, "require a TURN relay connection")
	name := flags.String("name", "remote-test", "machine name assigned to the agent credential")
	program := flags.String("program", "", "program to run remotely (agent only), e.g. /bin/bash")
	jsonOutput := flags.Bool("json", false, "machine listings as JSON")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	options := registryOptions{origin: *origin, tokenFile: *token, caFile: *ca, relay: *relay, json: *jsonOutput, terminal: true}
	if command != "agent" && *program != "" {
		fmt.Fprintln(os.Stderr, "--program is selected on the remote agent, not the local client")
		return 1
	}
	switch command {
	case "agent":
		if *program == "" {
			fmt.Fprintln(os.Stderr, "agent run requires --program; put its arguments after --")
			return 1
		}
		options.register = *name
		options.program = terminal.Program{Path: *program, Args: flags.Args()}
	case "connect":
		if flags.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "connect requires one machine name; place options before the machine name")
			return 1
		}
		options.machine = flags.Arg(0)
	case "machines":
		if flags.NArg() != 0 {
			fmt.Fprintln(os.Stderr, "machines does not accept positional arguments")
			return 1
		}
		options.machines = true
	}
	logger := log.New(os.Stderr, "", log.Ltime|log.Lmicroseconds)
	if options.origin == "" || options.tokenFile == "" {
		logger.Print("--registry and --token-file are required")
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	err := runRegistry(ctx, options, logger)
	if err == nil || errors.Is(err, context.Canceled) {
		return 0
	}
	var exit *terminal.ExitError
	if errors.As(err, &exit) {
		logger.Printf("remote program exited with status %d", exit.Code)
		return exit.Code
	}
	logger.Printf("ERROR: %v", err)
	return 1
}
