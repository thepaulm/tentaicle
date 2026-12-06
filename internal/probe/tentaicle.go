package probe

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/thepaulm/tentaicle/internal/auth"
	"github.com/thepaulm/tentaicle/internal/terminal"
)

const tentaicleUsage = `usage: tentaicle login [flags]
       tentaicle logout [flags]
       tentaicle agent enroll [flags]
       tentaicle agent run [flags] -- [program arguments]
       tentaicle machines [flags]
       tentaicle connect [flags] <machine>
       tentaicle devices [flags]
       tentaicle device revoke [flags] <device-id>
       tentaicle machine revoke [flags] <machine>

shared flags: --registry <https-origin> --state-dir <private-directory>
agent flags: --name <machine> --program <executable> [--replace]
first Google agent enrollment and replacement: --approver-email <email>
test mode only: --token-file <file> --registry-ca <file>
terminal keys: Ctrl-B then d detaches; Ctrl-B then r redraws
`

// Tentaicle supports Google-approved identities and explicitly selected test tokens.
func Tentaicle(args []string) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(os.Stderr, tentaicleUsage)
		if len(args) == 0 {
			return 1
		}
		return 0
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	logger := log.New(os.Stderr, "", log.Ltime|log.Lmicroseconds)
	err := tentaicleCommand(ctx, args, logger)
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
func tentaicleCommand(ctx context.Context, args []string, logger *log.Logger) error {
	command := args[0]
	args = args[1:]
	if command == "agent" || command == "device" || command == "machine" {
		if len(args) == 0 {
			return errors.New(tentaicleUsage)
		}
		command += " " + args[0]
		args = args[1:]
	}
	switch command {
	case "login", "logout", "agent run", "agent enroll", "machines", "connect", "devices", "device revoke", "machine revoke":
	default:
		return errors.New("unknown tentaicle command")
	}
	flags := flag.NewFlagSet("tentaicle "+command, flag.ContinueOnError)
	origin := flags.String("registry", os.Getenv("TENTAICLE_REGISTRY_URL"), "HTTPS registry origin (saved after login/enrollment)")
	stateDir := flags.String("state-dir", "", "private identity directory")
	token := flags.String("token-file", os.Getenv("TENTAICLE_TOKEN_FILE"), "explicit test-mode credential file")
	ca := flags.String("registry-ca", os.Getenv("TENTAICLE_REGISTRY_CA"), "optional registry CA PEM file")
	relay := flags.Bool("relay-only", false, "require a TURN relay connection")
	name := flags.String("name", "", "machine name or login device label")
	program := flags.String("program", "", "program to run on this agent, e.g. /bin/bash")
	approver := flags.String("approver-email", "", "allow-listed Google email required to approve this agent enrollment")
	replace := flags.Bool("replace", false, "explicitly replace a machine after browser approval")
	jsonOutput := flags.Bool("json", false, "output listings as JSON")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	agent := command == "agent run" || command == "agent enroll"
	if *approver != "" && (!agent || *token != "") {
		return errors.New("--approver-email is only valid for Google agent enrollment")
	}
	if !agent && *program != "" {
		return errors.New("--program is selected on the remote agent")
	}
	if *replace && !agent {
		return errors.New("--replace is only valid for agent enrollment")
	}
	if (command == "connect" || command == "device revoke" || command == "machine revoke") && flags.NArg() != 1 {
		return errors.New("command requires one target; put flags before the target")
	}
	if command != "agent run" && command != "connect" && command != "device revoke" && command != "machine revoke" && flags.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	selectedProgram := terminal.Program{Path: *program, Args: flags.Args()}
	if command == "agent run" {
		if err := selectedProgram.Validate(); err != nil {
			return err
		}
	}
	if agent && os.Geteuid() == 0 {
		return errors.New("run the agent as your regular user, not root")
	}
	options := registryOptions{origin: *origin, tokenFile: *token, caFile: *ca, relay: *relay, json: *jsonOutput, terminal: true, program: selectedProgram}
	if *token != "" {
		if command != "agent run" && command != "connect" && command != "machines" {
			return errors.New("login and enrollment cannot use test tokens; unset TENTAICLE_TOKEN_FILE and omit --token-file")
		}
		if *replace {
			return errors.New("test credentials do not support enrollment replacement")
		}
		if *origin == "" {
			return errors.New("--registry is required in test mode")
		}
		if command == "agent run" {
			options.register = *name
			if options.register == "" {
				options.register = "remote-test"
			}
		}
	} else {
		role := "client"
		if agent {
			role = "agent"
		}
		client, err := auth.NewClient(*origin, *stateDir, role, *ca)
		if err != nil {
			return err
		}
		defer client.Close()
		options.account, options.origin = client, client.Origin
		switch command {
		case "login":
			label := *name
			if label == "" {
				label = auth.SafeDeviceName()
			}
			return client.Approval(ctx, label, "", false, os.Stderr)
		case "logout":
			return client.Logout(ctx)
		case "devices":
			var devices []auth.Device
			if err := client.Authenticated(ctx, http.MethodGet, "/v1/auth/devices", nil, &devices); err != nil {
				return err
			}
			if *jsonOutput {
				return json.NewEncoder(os.Stdout).Encode(devices)
			}
			fmt.Println("ID\tNAME\tREVOKED")
			for _, d := range devices {
				fmt.Printf("%s\t%s\t%t\n", d.ID, d.Name, d.Revoked)
			}
			return nil
		case "device revoke", "machine revoke":
			request := map[string]string{"kind": "client", "id": flags.Arg(0)}
			if command == "machine revoke" {
				request = map[string]string{"kind": "agent", "name": flags.Arg(0)}
			}
			return client.Authenticated(ctx, http.MethodPost, "/v1/auth/revoke", request, nil)
		case "agent run", "agent enroll":
			machine := *name
			if machine == "" {
				if saved, err := auth.LoadState(client.Dir, "agent"); err == nil {
					machine = saved.Name
				}
				if machine == "" {
					machine = auth.SafeDeviceName()
				}
			}
			savedApprover := *approver
			if *replace {
				savedApprover = ""
			}
			enrolled, err := client.Enrolled(ctx, machine, savedApprover)
			if err != nil {
				return err
			}
			if !enrolled || *replace {
				if err := client.Approval(ctx, machine, *approver, *replace, os.Stderr); err != nil {
					return err
				}
			}
			if command == "agent enroll" {
				return nil
			}
			options.register = machine
		}
	}
	switch command {
	case "machines":
		options.machines = true
	case "connect":
		options.machine = flags.Arg(0)
	}
	return runRegistry(ctx, options, logger)
}
