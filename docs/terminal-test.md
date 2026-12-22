# Run a selected remote program in a terminal

The `tentaicle` binary starts a program chosen by the remote host and attaches a local terminal to its PTY over WebRTC. `tentaicle-probe` remains a separate message-only transport tool. Neither application depends on tmux.

This guide uses the scoped-token test coordinator. For Google login, signed connection grants, and revocation leases, use [Google sign-in and remote enrollment](google-auth.md). Both modes keep one program running across successive client connections, with one attached client at a time. The program starts only after authenticated signaling and valid terminal parameters; Google mode also requires a signed grant before terminal frames. Detaching or losing the connection preserves the shell and its jobs. Stopping the agent ends the program. Multiple sessions remain planned.

## Update binaries first

The archives contain three executables: `tentaicle`, `tentaicle-probe`, and `tentaicle-server`. Update `tentaicle` on both peers and restart the agent to enable persistent detach. A coordinator that already supports terminal-mode registration needs no update for this change. Older message-only coordinators need the terminal-aware `tentaicle-server`; their existing token configuration and TLS files can remain in place.

Build locally with Go 1.26 or newer:

```sh
./scripts/build.sh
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

The agent registers immediately and waits for an authenticated terminal client. Leave this foreground agent running for the test. Add `--log-level debug` to see connection metadata such as ICE candidates in its console. The default level is `warn`.

In this test mode, `--name` must match the machine name assigned to `agent.token` in the coordinator's private `registry.json`. Changing only the startup flag cannot rename a remote. To rename the test machine, change that agent credential's `machine` value on the coordinator, restart the coordinator, and use the same new name in `agent run --name` and `connect`. Existing tokens and TLS files remain valid. The [Google enrollment flow](google-auth.md) lets you choose a name on first startup and approve it through a browser, without copying credentials or editing the registry.

`--program` is an executable path or a bare name resolved from the standard system executable path. Put application arguments after `--`. For example, `--program /bin/bash -- --noprofile --norc -i` starts interactive Bash without startup files. Arguments are passed directly to the program, with no shell command-string interpretation added by Tentaicle. Only the remote launch chooses the executable and arguments; the connecting client cannot replace them.

Programs start in the directory where you launched the agent. Their environment includes the account identity, `HOME`, `PWD`, a standard `PATH`, the account's login shell, the client's terminal type and locale, and a `TENTAICLE_SESSION` marker. Agent variables such as `SSH_AUTH_SOCK`, `DISPLAY`, and `DBUS_SESSION_BUS_ADDRESS` are not inherited. Use Bash's `-l` argument when you want its login startup files to set up the rest of your environment.

Reattachment keeps the program's existing working directory, environment, and jobs. `TERM` and locale remain those of the first client; attaching from a different terminal type may render imperfectly. If the program exits, the agent waits and starts a fresh instance of the configured program when the next client attaches.

### Launch an agent command directly

Use `--agent` to run a command or alias when a client connects.

```sh
./tentaicle agent run --name remote-a --agent codex
./tentaicle agent run --name remote-b --agent claude
```

`--agent codex` is shorthand for `--program <login shell> -- -lic 'codex'`,
where the login shell is the remote account's (from `/etc/passwd` on Linux,
Directory Services on macOS). It runs as an interactive login shell, so it
finds programs on the `PATH` that shell's profile sets up, such as
`~/.local/bin` added in `~/.zshrc` or `~/.bash_profile`. Bash, zsh, fish, sh,
dash, ash, ksh, mksh, oksh and yash are used as they are; for any other login
shell (csh, tcsh, a nologin shell) `--agent` uses `/bin/bash`.

Each shell reads its own startup files. Interactive login Bash loads
`/etc/profile` and the first readable file among `~/.bash_profile`,
`~/.bash_login`, and `~/.profile`; to use aliases from `~/.bashrc`, source it
from your login profile or use `--program /bin/bash -- -ic 'codex'`.
Interactive login zsh reads `.zprofile` and `.zshrc` from its startup directory,
which defaults to the account's home directory and can be set with `ZDOTDIR`.
If zsh finds no user startup files, Tentaicle uses a noninteractive login
shell to avoid the new-user menu. Fish loads `~/.config/fish/config.fish`.
To pass arguments to the tool, quote the whole command as one value to
`--agent`, in the login shell's syntax. Use either `--agent` or `--program`
with its arguments after `--`.

`agent run` and `agent start` check simple commands with a literal,
unquoted executable or alias name in that login shell before enrolling.
Compound commands and command names computed by the shell are resolved when
the session opens.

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
| Ctrl-B then `d` | Detach the client, leaving the remote program and agent running |
| Ctrl-B then `r` | Prompt the remote application to redraw by briefly changing and restoring PTY size |
| Ctrl-B then Ctrl-B | Send a literal Ctrl-B |

Hold Ctrl and press `B`, release both keys, then press `d`. Rerun the same `connect` command to resume. `/quit` belongs to the message probe. Typing `exit` or Ctrl-D at an empty Bash prompt still ends Bash.

While detached the agent continues storing up to 1 MiB of terminal output in memory. Reattachment replays text with selected display controls for cursor movement, erasing, color, and the alternate screen. It also requests a redraw. Replay filters out terminal queries and clipboard controls. A notice marks discarded older output. A different terminal size or truncated history can still affect the restored screen. Use Ctrl-B then `r` if an application needs another redraw. No terminal history is written to disk.

Client reconnection is manual. After detach, connection loss, or program exit, the agent opens a fresh registry connection, briefly changing presence while it becomes available again. It retries registry failures after its initial successful registration, with a delay capped at five seconds; rejected credentials stop the agent. Stopping or restarting the agent loses its shell and history. Automatic client reconnection, output offsets, and input acknowledgments remain planned, so input delivery at the instant of network loss is uncertain.

On program exit or agent shutdown, the agent sends graceful termination, closes the PTY, and force-kills remaining tracked processes after five seconds. Linux cleanup tracks the PTY session, including job-control process groups; macOS uses a snapshot of the program's descendant processes. Daemonized processes that leave the terminal session are outside this prototype's process supervision.

## Network configuration

Use the same registry and ICE configuration as the message test. For the STUN-only setup, the registry supplies `stun:YOUR_EC2_PUBLIC_IP:43818`; omit `--relay-only`. For an authenticated TURN test, add `--relay-only` to both terminal commands and confirm a relayed path. Peers receive ICE settings from the registry rather than taking their own TURN credentials.

Linux tests cover PTY execution, literal arguments, clean environment construction, Ctrl-C, resizing, Unicode and binary output, output backpressure, exit status, process cleanup, terminal restoration, shell survival after detach and connection loss, successive registry attachments, and bounded replay filtering. Linux and macOS binaries are cross-built for amd64 and arm64; macOS runtime validation and the real EC2/two-machine test are still pending.
