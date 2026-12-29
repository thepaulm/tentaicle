# Tentaicle

Tentaicle gives you a remote terminal for a shell, Codex, Claude, or another
program. Sign in with Google and enroll remotes under your account. The HTTPS
registry handles authentication and machine discovery, and the terminal
connects over WebRTC.

## Install

Download `tentaicle-<os>-<arch>.tar.gz` and `SHA256SUMS` from the
[latest GitHub release](https://github.com/thepaulm/tentaicle/releases/latest).
Choose `linux` for Linux or `darwin` for macOS. Choose `amd64` for Intel or
AMD x86-64, or `arm64` for Arm64, including Apple silicon.

For example, on Linux x86-64, run these commands in the download directory.

```sh
archive=tentaicle-linux-amd64.tar.gz
awk -v archive="$archive" '$2 == archive' SHA256SUMS | shasum -a 256 -c &&
  tar -xzf "$archive" &&
  install -d "$HOME/.local/bin" &&
  install -m 0755 tentaicle "$HOME/.local/bin/tentaicle"
```

Make sure `$HOME/.local/bin` is on your `PATH`. Install `tentaicle` on both
the computer you connect from and each remote.

## Remote dashboard

Run `tentaicle-tui` after `tentaicle login` to see all enrolled machines and
their sessions. The opening table shows one row per machine with a color-coded
state, session summary, and last-seen time when the terminal is wide enough.
The dashboard refreshes automatically and uses the CLI's saved login and
registry settings.

- **↑/↓** move between rows. **Enter** opens a machine's session list or
  attaches to the selected session. **Esc** returns to the machine list.
- **s** toggles sorting by state or name. State sort puts connected,
  reconnecting, and busy machines first, then online, unavailable, and offline
  machines. Machines within each state are sorted by name.
- **n** creates a session on the selected machine. Enter a name or press
  **Enter** to let the dashboard pick one. Taking over a session attached
  elsewhere requires confirmation.
- **x** or **Delete** opens a confirmation to end the selected session and its
  jobs. Press **y** to confirm or **Esc** to cancel. This also works when the
  Connected sidebar has focus.
- On the machine list, select an offline machine and press **x** or **Delete**,
  then **y** to revoke its enrollment and remove it from the list. If it returns,
  re-enroll it on that machine before starting the agent again.
- **/** filters by machine or session name, **r** refreshes, and **q** quits
  from Home. Quitting asks before detaching any remaining connections.

The **Connected** sidebar lists the sessions attached in this dashboard.
Sessions keep receiving output while you browse Home or use another terminal.
On narrow terminals, open the sidebar with its keyboard shortcut.

Press **Ctrl-B**, release both keys, then press one of these keys.

| Key | Action |
| --- | --- |
| **↑ / ↓** | Switch to the previous or next connected session |
| **h** | Go Home and leave all sessions connected |
| **s** | Focus the Connected list. Use **↑ / ↓** and **Enter** to open a session, or **Esc** to go back |
| **d** | Detach the current session and go Home. Its remote shell keeps running |
| **r** | Ask the remote terminal application to redraw |
| **Ctrl-B** | Send a literal Ctrl-B to the remote |

Use **Shift+Page Up / Page Down** in the terminal to scroll through recent output.

From the extracted release archive, install the dashboard on the computer
you connect from.

```sh
install -m 0755 tentaicle-tui "$HOME/.local/bin/tentaicle-tui"
```

To build locally, run `./scripts/build.sh` and then `./bin/tentaicle-tui`.
Use `tentaicle-tui --help` for registry, state directory, CA, and relay settings.

## Mobile app

The Flutter app for Android and iOS signs in through your Tentaicle registry,
lists machines and sessions, and opens an interactive terminal. See the
[mobile setup guide](mobile/README.md).

## Build from source

Build with Go 1.26 or newer.

```sh
./scripts/build.sh
```

Install the resulting `bin/tentaicle` on your `PATH`.

The build disables cgo, so Linux binaries are statically linked. To build for
a Linux x86-64 remote from another platform, run:

```sh
GOOS=linux GOARCH=amd64 ./scripts/build.sh bin/linux-amd64
```

## Sign in and connect

Use the HTTPS URL of your Tentaicle registry. A registry administrator must
allow your Google email before you sign in. If you're setting up a registry,
follow the [Google OAuth deployment guide](docs/google-auth.md#google-project-and-public-https).
The peers use the registry's public HTTPS certificate and store their own
credentials automatically.

1. On your local computer, sign in.

   ```sh
   tentaicle login --registry https://registry.example.com:43817
   ```

   Open the URL printed by the CLI, enter the code, and approve the device with
   your Google account. You can open the approval page on another device.

2. On the remote computer, sign in with the same Google account and start a
   named agent as your regular OS user.

   ```sh
   tentaicle login --registry https://registry.example.com:43817
   tentaicle agent start --name office-pc
   ```

   The saved login authorizes first enrollment. Later starts reuse the agent's
   own identity. The agent runs in the background under your OS account.
   Use `tentaicle agent status` to check it or `tentaicle agent stop` to stop it.
   Run `tentaicle show agents` to list running agents for your local OS account.
   Add `--all` to include stopped enrollments in the default state directory.

   Agent logs begin with the date, time, and machine name. By default they show
   warnings and errors. Use `--log-level debug` on `agent run` or `agent start`
   to see WebRTC and ICE candidate details, or choose `info` or `error`.
   You can also set `TENTAICLE_LOG_LEVEL` or the `log_level` key in the user
   config. Background diagnostics go to `agent.log` in the agent's state directory.

   To open directly into Codex or Claude, use `--agent codex` or
   `--agent claude` in place of the `--program` option and its arguments.
   The shorthand runs in the remote account's own login shell (Bash, zsh, fish
   and other sh-like shells; `/bin/bash` otherwise), so it finds what that
   shell's profile puts on `PATH`, and checks simple commands there at startup.
   New sessions start in the directory where you ran `agent run` or `agent start`.
   For example, run `tentaicle agent start --name office-pc --agent 'codex resume'`
   from the project directory.

3. Back on your local computer, list your remotes and connect.

   ```sh
   tentaicle machines
   tentaicle connect office-pc
   ```

Press **Ctrl-B**, release both keys, then press **d** to detach. Run the same
`connect` command to resume the default session. With no machine argument,
`tentaicle connect` offers a picker for available machines and sessions.

```sh
tentaicle connect --new --name work office-pc
tentaicle sessions --json office-pc
tentaicle attach office-pc work
tentaicle terminate office-pc work
```

On the agent's computer, use `tentaicle local new --name work`, `tentaicle local sessions`,
or `tentaicle local attach work`. Local commands work during a coordinator outage.

To run different programs in named sessions on one enrolled machine, run these
commands on that machine as the agent's OS user. Start the background agent
once from the project directory, then create and attach to each session.

```sh
tentaicle agent start --name home
tentaicle agent run --name home --session claude --agent claude
# Press Ctrl-B, then d to detach before creating the next session.
tentaicle agent run --name home --session codex --agent codex
```

`--session` creates an individual session on the running agent. You can omit
`--name` when exactly one local agent is running. Reattach from a client with
`tentaicle attach home claude` or select the session under `home` in the TUI.

Each agent supports up to eight running sessions and one client per session.
Add `--takeover` to an attach command to
displace the current client. If you've enrolled several agents on the same
computer, use `--state-dir` to select one when creating a local session.

Sessions survive detachment and brief network interruptions. Updated clients and
coordinators can reconnect for up to a minute and replay missed output. A session
keeps the `TERM` it was created with. Stopping or restarting the agent ends its sessions.

Use `tentaicle doctor office-pc` to test sign-in and WebRTC, or add
`--relay-only` before the machine name to require TURN. Use
`tentaicle agent start --inhibit-sleep` to request idle-sleep inhibition.
Linux logout survival depends on the host's logind settings.

The per-user `tentaicle/config.json` can set `registry`, `relay_only`, and
`inhibit_sleep`. Place it under `$XDG_CONFIG_HOME` (default `~/.config`) on
Linux or `~/Library/Application Support` on macOS. The corresponding
`TENTAICLE_REGISTRY_URL`, `TENTAICLE_RELAY_ONLY`, and
`TENTAICLE_INHIBIT_SLEEP` environment variables override the file, and command
flags override both.

## Administration and integrations

- [Manage access](docs/google-auth.md#invite-users-as-a-registry-administrator)
  to let other Google accounts enroll remotes in their own namespaces.
- [Connect from Herdr](docs/herdr.md) to open an enrolled remote in a local tab or split.
- [Deploy the coordinator on AWS](docs/aws.md)
- [Architecture and roadmap](PLAN.md)

## Development checks

```sh
go test ./...
go test -race ./...
go vet ./...
```

The automated tests use a local identity provider and run without production
Google credentials.
