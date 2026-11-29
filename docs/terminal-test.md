# Run a selected remote program in a terminal

The `tentaicle` binary starts a program chosen by the remote host and attaches a local terminal to its PTY over WebRTC. `tentaicle-probe` remains a separate message-only transport tool. Neither application depends on tmux.

This foreground prototype runs one program for one connection. It starts the program only after the registry has authenticated both peers, routed a matching terminal-mode offer, and the local terminal has supplied valid terminal parameters. Disconnecting or exiting either peer ends the program and the agent process. Persistent detached sessions, replay, multiple sessions, Google login, signed authorization grants, and leases remain planned.

## Update binaries first

The archives now contain three executables: `tentaicle`, `tentaicle-probe`, and `tentaicle-server`. Update the coordinator and both peers from the new archive for their platform. The coordinator needs the new terminal-mode registration support. Its existing token configuration and TLS files can remain in place; restart it after replacing its binary.

Build locally with Go 1.26 or newer:

```sh
go build -o bin/ ./cmd/...
```

Or build all Linux/macOS archives for amd64/arm64:

```sh
bash scripts/build-test-archives.sh
```

The archive filenames retain the existing `tentaicle-probe-<os>-<arch>.tar.gz` names for compatibility, even though they now contain the terminal CLI as well.

## Remote host: choose the program

Copy `tentaicle`, its assigned `agent.token`, and the registry's `ca.crt` to a private directory on the remote host. Run the agent as your ordinary account; it refuses root execution. A client credential for the same configured user authorizes access to this program, so keep that credential private.

```sh
chmod 600 ./agent.token

./tentaicle agent run \
  --registry https://YOUR_REGISTRY_HOST:43817 \
  --registry-ca ./ca.crt \
  --token-file ./agent.token \
  --name remote-test \
  --program /bin/bash -- -l
```

The agent registers immediately and waits for an authenticated terminal client. Leave this foreground agent running for the test. Its startup console shows connection metadata, not the program's terminal output.

`--program` is an executable path or a bare name resolved from the standard system executable path. Put application arguments after `--`. For example, `--program /bin/bash -- --noprofile --norc -i` starts interactive Bash without startup files. Arguments are passed directly to the program, with no shell command-string interpretation added by Tentaicle. Only the remote launch chooses the executable and arguments; the connecting client cannot replace them.

Programs start in the account's home directory with a minimal environment: account identity/home, a standard `PATH`, the account's login shell, the client's terminal type and locale, and a `TENTAICLE_SESSION` marker. Agent variables such as `SSH_AUTH_SOCK`, `DISPLAY`, and `DBUS_SESSION_BUS_ADDRESS` are not inherited. Use Bash's `-l` argument when you want its login startup files to set up the rest of your environment.

## Local host: discover and attach

Keep `client.token` and `ca.crt` on your local machine. From the repository:

```sh
./bin/tentaicle machines \
  --registry https://YOUR_REGISTRY_HOST:43817 \
  --registry-ca "$HOME/tentaicle-client-test/ca.crt" \
  --token-file "$HOME/tentaicle-client-test/client.token"

./bin/tentaicle connect \
  --registry https://YOUR_REGISTRY_HOST:43817 \
  --registry-ca "$HOME/tentaicle-client-test/ca.crt" \
  --token-file "$HOME/tentaicle-client-test/client.token" \
  remote-test
```

The inventory includes a `MODE` column; the remote agent advertises `terminal`. A message-only probe cannot connect to a terminal-mode agent, and a terminal client cannot attach to a message-only agent.

Common connection flags can also be supplied through `TENTAICLE_REGISTRY_URL`, `TENTAICLE_TOKEN_FILE`, and `TENTAICLE_REGISTRY_CA`. Command flags take precedence. Put flags before the machine name in `connect`.

Local stdin and stdout must be terminals. Terminal bytes are forwarded without logging or encoding changes. The client puts its terminal into raw mode while attached and restores it on exit or connection failure. Resize events are propagated to the PTY; the remote exit status becomes the CLI exit status.

| Input | Behavior |
|---|---|
| Ctrl-C | Delivered to the remote PTY, so it interrupts the foreground application |
| Ctrl-] then `d` | Disconnect; in this prototype this also ends the remote program |
| Ctrl-] then `r` | Prompt the remote application to redraw by briefly changing and restoring PTY size |
| Ctrl-] then Ctrl-] | Send a literal Ctrl-] |

`/quit` is a message-probe command, not a terminal escape. Inside Bash, use `exit` to finish normally. On disconnect the agent sends graceful termination, closes its PTY, and force-kills remaining tracked processes after five seconds. Linux cleanup tracks the PTY session, including job-control process groups; macOS uses a snapshot of the program's descendant processes. Daemonized processes that leave the terminal session are outside this prototype's process supervision.

## Network configuration

Use the same registry and ICE configuration as the message test. For the STUN-only setup, the registry supplies `stun:YOUR_EC2_PUBLIC_IP:43818`; omit `--relay-only`. For an authenticated TURN test, add `--relay-only` to both terminal commands and confirm a relayed path. Peers receive ICE settings from the registry rather than taking their own TURN credentials.

Linux tests cover PTY execution, literal arguments, clean environment construction, Ctrl-C, resizing, Unicode and binary output, output backpressure, exit status, process cleanup, and terminal restoration after connection loss. Linux and macOS binaries are cross-built for amd64 and arm64; macOS runtime validation and the real EC2/two-machine test are still pending.
