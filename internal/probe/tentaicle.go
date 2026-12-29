package probe

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/pion/logging"
	"github.com/thepaulm/tentaicle/internal/auth"
	"github.com/thepaulm/tentaicle/internal/terminal"
)

const tentaicleUsage = `usage: tentaicle login [flags]
       tentaicle logout [flags]
       tentaicle agent enroll [flags]
       tentaicle agent run|start [flags] -- [program arguments]
       tentaicle agent run [--name <machine>] --session <session> --agent <shell-command>
       tentaicle agent stop|status [flags]
       tentaicle show agents [--all]
       tentaicle local new|sessions [flags]
       tentaicle local attach [flags] <session>
       tentaicle machines [flags]
       tentaicle doctor [flags] [machine]
       tentaicle connect [flags] [machine]
       tentaicle sessions [--json | --agent-type] <machine>
       tentaicle attach [--takeover] <machine> <session>
       tentaicle exec <machine> [--] <command...>
       tentaicle terminate <machine> <session>
       tentaicle devices [flags]
       tentaicle device revoke [flags] <device-id>
       tentaicle machine revoke [flags] <machine>
       tentaicle users add [flags] <google-email>

shared flags: --registry <https-origin> --state-dir <private-directory>
agent run/start flags: --name <machine> [--program <executable> | --agent <shell-command>] [--log-level <level>] [--replace] [--allow-exec]
Google agent identities are saved separately by machine name.
Google agent enrollment uses your saved login, or accepts --registry and --approver-email.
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
	code := tentaicleExitCode(args[0], tentaicleCommand(ctx, args, logger), logger)
	if logFile, ok := logger.Writer().(*agentLog); ok {
		logger.SetOutput(io.Discard)
		logFile.Close()
	}
	return code
}

func tentaicleExitCode(command string, err error, logger *log.Logger) int {
	if err == nil || command != "exec" && errors.Is(err, context.Canceled) {
		return 0
	}
	var exit *terminal.ExitError
	if errors.As(err, &exit) {
		if command == "exec" {
			return exit.Code
		}
		logger.Printf("remote program exited with status %d", exit.Code)
		return exit.Code
	}
	logger.Printf("ERROR: %v", err)
	return 1
}
func tentaicleCommand(ctx context.Context, args []string, logger *log.Logger) error {
	command := args[0]
	args = args[1:]
	if command == "agent" || command == "device" || command == "machine" || command == "users" || command == "local" || command == "show" {
		if len(args) == 0 {
			return errors.New(tentaicleUsage)
		}
		command += " " + args[0]
		args = args[1:]
	}
	switch command {
	case "show agents":
		flags := flag.NewFlagSet("tentaicle show agents", flag.ContinueOnError)
		all := flags.Bool("all", false, "include stopped local agents")
		if err := flags.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil
			}
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("unexpected positional arguments")
		}
		return showAgents(ctx, os.Stdout, *all)
	case "login", "logout", "agent run", "agent start", "agent stop", "agent status", "agent enroll", "machines", "connect", "devices", "device revoke", "machine revoke", "users add", "sessions", "attach", "terminate", "exec", "local new", "local sessions", "local attach", "doctor":
	default:
		return errors.New("unknown tentaicle command")
	}
	args = moveTakeoverFlag(command, args)
	flags := flag.NewFlagSet("tentaicle "+command, flag.ContinueOnError)
	remote := addRemoteFlags(flags)
	origin, stateDir, ca, relay := &remote.origin, &remote.stateDir, &remote.ca, &remote.relay
	token := flags.String("token-file", os.Getenv("TENTAICLE_TOKEN_FILE"), "explicit test-mode credential file")
	name := flags.String("name", "", "machine name or login device label")
	program := flags.String("program", "", "program to run on this agent, e.g. /bin/bash")
	runAgent := command == "agent run" || command == "agent start"
	var sessionName string
	if command == "agent run" {
		flags.StringVar(&sessionName, "session", "", "create and attach to a named session on the running local agent")
	}
	var agentCommand string
	var logLevel string
	if runAgent {
		flags.StringVar(&logLevel, "log-level", "warn", "agent log level: error, warn, info, or debug")
		flags.Func("agent", "command to run with your login shell's -lic, e.g. codex", func(value string) error {
			if strings.TrimSpace(value) == "" {
				return errors.New("a shell command is required")
			}
			agentCommand = value
			return nil
		})
	}
	approver := flags.String("approver-email", "", "Google email to approve this agent enrollment (defaults to the signed-in account)")
	replace := flags.Bool("replace", false, "explicitly replace a machine after browser approval")
	jsonOutput := flags.Bool("json", false, "output listings as JSON")
	var agentType bool
	if command == "sessions" {
		flags.BoolVar(&agentType, "agent-type", false, "print the recognized agent type in the default session")
	}
	takeover := flags.Bool("takeover", false, "take over an attached session")
	newSession := flags.Bool("new", false, "create a new session when connecting")
	inhibit := flags.Bool("inhibit-sleep", false, "inhibit idle sleep while the agent runs")
	allowExec := flags.Bool("allow-exec", false, "let authorized clients run commands with tentaicle exec")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	sessionRun := flagVisits(flags)["session"]
	if sessionRun {
		if sessionName == "" || agentCommand == "" || flags.NArg() != 0 {
			return errors.New("--session requires a session name and --agent, with no trailing arguments")
		}
		for option := range flagVisits(flags) {
			switch option {
			case "name", "state-dir", "session", "agent":
			default:
				return fmt.Errorf("--%s cannot be used with --session", option)
			}
		}
	}
	agent := runAgent || command == "agent enroll"
	local := sessionRun || strings.HasPrefix(command, "local ") || command == "agent stop" || command == "agent status"
	var agentLevel logging.LogLevel
	if runAgent {
		agentLogPrefix(logger, *name)
	}
	if !local {
		config, err := readUserConfig()
		if err != nil {
			return err
		}
		if err := remote.applyConfig(flags, config); err != nil {
			return err
		}
		if runAgent {
			if !flagVisits(flags)["log-level"] {
				if value, ok := os.LookupEnv("TENTAICLE_LOG_LEVEL"); ok {
					logLevel = value
				} else if config.LogLevel != "" {
					logLevel = config.LogLevel
				}
			}
			agentLevel, err = parseAgentLogLevel(logLevel)
			if err != nil {
				return err
			}
			*inhibit, err = configBool(flags, "inhibit-sleep", "TENTAICLE_INHIBIT_SLEEP", config.InhibitSleep)
			if err != nil {
				return err
			}
		}
	}
	if *inhibit && !runAgent {
		return errors.New("--inhibit-sleep requires agent start or run")
	}
	if *takeover && command != "attach" && command != "local attach" {
		return errors.New("--takeover requires attach")
	}
	if *allowExec && !runAgent {
		return errors.New("--allow-exec requires agent start or run")
	}
	if *newSession && command != "connect" {
		return errors.New("--new requires connect")
	}
	if agentType && *jsonOutput {
		return errors.New("choose either --json or --agent-type")
	}
	if sessionRun && *stateDir == "" && *name == "" {
		dir, err := runningAgentStateDir(ctx)
		if err != nil {
			return err
		}
		*stateDir = dir
	}
	if local {
		if *stateDir == "" {
			agentName := *name
			if command == "local new" {
				agentName = ""
			}
			dir, err := auth.DefaultAgentStateDir(agentName)
			if err != nil {
				return err
			}
			*stateDir = dir
		}
		switch command {
		case "agent run":
			start := terminal.Start{Action: "new-agent", Name: sessionName, Command: agentCommand}
			return localCommand(ctx, *stateDir, start, false)
		case "agent stop", "agent status":
			if flags.NArg() != 0 {
				return errors.New("unexpected positional arguments")
			}
			return agentStatus(ctx, *stateDir, command == "agent stop")
		case "local attach":
			if flags.NArg() != 1 {
				return errors.New("local attach requires a session")
			}
			return localCommand(ctx, *stateDir, terminal.Start{Action: "attach", Target: flags.Arg(0), Takeover: *takeover}, false)
		default:
			if flags.NArg() != 0 {
				return errors.New("unexpected positional arguments")
			}
			if command == "local new" {
				return localCommand(ctx, *stateDir, terminal.Start{Action: "new", Name: *name}, false)
			}
			return localCommand(ctx, *stateDir, terminal.Start{Action: "list"}, *jsonOutput)
		}
	}
	if *approver != "" && (!agent || *token != "") {
		return errors.New("--approver-email is only valid for Google agent enrollment")
	}
	if !agent && *program != "" {
		return errors.New("--program is selected on the remote agent")
	}
	if *replace && !agent {
		return errors.New("--replace is only valid for agent enrollment")
	}
	switch command {
	case "doctor":
		if flags.NArg() > 1 || *relay && flags.NArg() != 1 {
			return errors.New("doctor accepts one machine; --relay-only requires it")
		}
	case "connect":
		if flags.NArg() > 1 || flags.NArg() == 0 && !interactive() {
			return errors.New("connect requires a machine outside an interactive terminal")
		}
	case "exec":
		if flags.NArg() < 2 || flags.NArg() == 2 && flags.Arg(1) == "--" {
			return errors.New("exec requires a machine and a command")
		}
		// Keep stdout clean for the remote command's bytes.
		logger = log.New(io.Discard, "", 0)
	case "attach", "terminate":
		if flags.NArg() != 2 {
			return errors.New("command requires a machine and session")
		}
	case "sessions", "device revoke", "machine revoke", "users add":
		if flags.NArg() != 1 {
			return errors.New("command requires one target; put flags before the target")
		}
	case "agent run", "agent start":
	default:
		if flags.NArg() != 0 {
			return errors.New("unexpected positional arguments")
		}
	}
	selectedProgram := terminal.Program{Path: *program, Args: flags.Args()}
	if runAgent {
		if agentCommand != "" {
			if *program != "" || flags.NArg() != 0 {
				return errors.New("--agent cannot be combined with --program or trailing program arguments")
			}
			selectedProgram = terminal.AgentProgram(ctx, agentCommand)
		}
		dir, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("get agent launch directory: %w", err)
		}
		selectedProgram.Dir = dir
		selectedProgram.AllowExec = *allowExec
		if err := selectedProgram.Validate(); err != nil {
			return err
		}
		if agentCommand != "" {
			if err := terminal.CheckAgentCommand(ctx, selectedProgram); err != nil {
				return err
			}
		}
	}
	if agent && os.Geteuid() == 0 {
		return errors.New("run the agent as your regular user, not root")
	}
	options := registryOptions{origin: *origin, tokenFile: *token, caFile: *ca, relay: *relay, json: *jsonOutput, terminal: true, program: selectedProgram, agentLogLevel: agentLevel}
	if *token != "" {
		if command != "agent run" && command != "connect" && command != "machines" {
			return errors.New("this command requires Google sign-in; unset TENTAICLE_TOKEN_FILE and omit --token-file")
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
			agentLogPrefix(logger, options.register)
		}
	} else {
		role := "client"
		loginDir := *stateDir
		if agent {
			role = "agent"
			if loginDir == "" {
				dir, err := auth.DefaultStateDir()
				if err != nil {
					return err
				}
				loginDir = dir
			}
			if *stateDir == "" {
				dir, err := auth.DefaultAgentStateDir(*name)
				if err != nil {
					return err
				}
				*stateDir = dir
			}
			if *origin == "" {
				address, err := savedAgentRegistry(*stateDir, loginDir)
				if err != nil {
					return err
				}
				*origin = address
			}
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
		case "users add":
			var result struct {
				Email string `json:"email"`
			}
			err := client.Authenticated(ctx, http.MethodPost, "/v1/auth/users", map[string]string{"email": flags.Arg(0)}, &result)
			if errors.Is(err, auth.ErrDenied) {
				return errors.New("sign in with a registry administrator's Google account to add users")
			}
			if err != nil {
				return err
			}
			fmt.Printf("Enabled %s\n", result.Email)
			return nil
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
		case "machine revoke":
			return client.RevokeMachine(ctx, flags.Arg(0), "")
		case "device revoke":
			request := map[string]string{"kind": "client", "id": flags.Arg(0)}
			return client.Authenticated(ctx, http.MethodPost, "/v1/auth/revoke", request, nil)
		case "doctor":
			return doctor(ctx, options, flags.Arg(0), logger)
		case "agent run", "agent start", "agent enroll":
			lock, err := lockAgent(client.Dir)
			if err != nil {
				return err
			}
			defer lock.Close()
			machine := *name
			if machine == "" {
				if saved, err := auth.LoadState(client.Dir, "agent"); err == nil {
					machine = saved.Name
				}
				if machine == "" {
					machine = auth.SafeDeviceName()
				}
			}
			if runAgent {
				agentLogPrefix(logger, machine)
				if agentReadyFile() != nil {
					logger.SetOutput(&agentLog{dir: client.Dir})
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
				if err := enrollAgent(ctx, client, loginDir, *ca, machine, *approver, *replace); err != nil {
					return err
				}
			}
			if command == "agent enroll" {
				return nil
			}
			if command == "agent start" {
				if enabled, _ := logoutKillsProcesses(ctx); enabled {
					diagnosticLogf(logger, agentLevel, logging.LogLevelWarn, "logind KillUserProcesses=yes may stop the agent when you log out")
				}
				lock.Close()
				return startAgent(ctx, client.Dir, client.Origin, machine, *ca, logLevel, *relay, *inhibit, selectedProgram)
			}
			options.register, options.stateDir = machine, client.Dir
			if *inhibit {
				if err := writeAgentMarker(client.Dir, "inhibiting", []byte("requested\n")); err != nil {
					return err
				}
				defer os.Remove(filepath.Join(client.Dir, "inhibiting"))
				release, err := inhibitSleep(ctx)
				if err != nil {
					diagnosticLogf(logger, agentLevel, logging.LogLevelWarn, "sleep inhibition unavailable: %v", err)
				} else {
					defer release()
					if err := writeAgentMarker(client.Dir, "inhibiting", []byte("active\n")); err != nil {
						return err
					}
				}
			}
		}
	}
	switch command {
	case "machines":
		options.machines = true
	case "connect":
		options.machine = flags.Arg(0)
		options.chooseMachine = options.machine == ""
		options.pickSession = options.chooseMachine && !*newSession && *token == ""
		if *newSession || *name != "" {
			options.request = terminal.Start{Action: "new", Name: *name}
			options.pickSession = false
		}
	case "sessions":
		options.machine = flags.Arg(0)
		options.request = terminal.Start{Action: "list"}
		if agentType {
			ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			var sessions []terminal.SessionInfo
			options.sessionResult = &sessions
			if err := runRegistry(ctx, options, logger); err != nil {
				return err
			}
			for _, session := range sessions {
				if session.Default {
					if kind := terminal.SupportedAgentType(session.AgentType); kind != "" {
						_, err := fmt.Fprintln(os.Stdout, kind)
						return err
					}
					break
				}
			}
			return nil
		}
	case "attach":
		options.machine = flags.Arg(0)
		options.request = terminal.Start{Action: "attach", Target: flags.Arg(1), Takeover: *takeover}
	case "exec":
		options.machine = flags.Arg(0)
		words := flags.Args()[1:]
		if words[0] == "--" {
			words = words[1:]
		}
		// Joined with spaces and run by the remote shell, as ssh does.
		options.request = terminal.Start{Action: "exec", Command: strings.Join(words, " "), Lang: os.Getenv("LANG")}
	case "terminate":
		options.machine = flags.Arg(0)
		options.request = terminal.Start{Action: "terminate", Target: flags.Arg(1)}
	}
	return runRegistry(ctx, options, logger)
}

func moveTakeoverFlag(command string, args []string) []string {
	if command != "attach" && command != "local attach" {
		return args
	}
	if len(args) == 0 || args[len(args)-1] != "--takeover" {
		return args
	}
	return append([]string{"--takeover"}, args[:len(args)-1]...)
}

func savedAgentRegistry(agentDir, loginDir string) (string, error) {
	saved, err := auth.LoadState(agentDir, "agent")
	if err == nil {
		return saved.Origin, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	saved, err = auth.LoadState(loginDir, "client")
	if errors.Is(err, os.ErrNotExist) || (err == nil && saved.ID == "") {
		return "", errors.New("run tentaicle login --registry before enrolling, or supply --registry and --approver-email")
	}
	return saved.Origin, err
}

func enrollAgent(ctx context.Context, agent *auth.Client, loginDir, ca, machine, email string, replace bool) error {
	if email != "" {
		return agent.Approval(ctx, machine, email, replace, os.Stderr)
	}
	login, err := auth.NewClient("", loginDir, "client", ca)
	if err != nil {
		return fmt.Errorf("load the login for agent enrollment (run tentaicle login, or supply --approver-email): %w", err)
	}
	defer login.Close()
	if login.Origin != agent.Origin {
		return fmt.Errorf("sign in to %s or supply --approver-email for this registry", agent.Origin)
	}
	if !replace {
		err := agent.EnrollWithLogin(ctx, login, machine)
		if err == nil {
			fmt.Fprintf(os.Stderr, "Enrolled agent %q using saved login.\n", machine)
			return nil
		}
		if !errors.Is(err, auth.ErrEnrollmentUnavailable) {
			return fmt.Errorf("enroll agent with saved login: %w", err)
		}
	}
	email, err = login.SignedInEmail(ctx)
	if err != nil {
		return fmt.Errorf("read the signed-in Google account (run tentaicle login again if needed): %w", err)
	}
	return agent.Approval(ctx, machine, email, replace, os.Stderr)
}
