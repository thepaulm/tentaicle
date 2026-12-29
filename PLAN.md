# Tentaicle implementation plan

## Summary

Build a personal remote-terminal application for Linux and macOS. Users authenticate with Google, enroll machines, list available machines and sessions, and connect through encrypted WebRTC data channels.

Use Go and [Pion WebRTC](https://github.com/pion/webrtc). A trusted coordinator provides identity, machine discovery, authorization, and signaling. Any explicitly allowed user who completes Google sign-in may reach their enrolled machines; no per-device pairing or access to the remote host is required. Terminal traffic travels directly between peers when possible, with the existing AWS TURN server providing relay fallback.

Sessions run under the agent’s OS account and survive network disconnects. They do not survive agent restarts or machine reboots. No tmux dependency.

The repository includes Google browser approval, SQLite identities, signed
grants and leases, persistent signaling, named PTY sessions, local attachments,
takeover, reconnect with replay and input acknowledgments, and background agent
management. The coordinator includes TURN credential issuance, signing-key
rotation, access-event metadata, and daily SQLite backups. See the
[Google-auth deployment guide](docs/google-auth.md) and the [AWS guide](docs/aws.md).
Live Google sign-in, deployment TURN relay, and macOS runtime behavior still
require validation on the intended infrastructure.

## Architecture and interfaces

### Executables and commands

Maintain one Go module producing a `tentaicle` CLI/agent binary, a `tentaicle-tui` remote dashboard, and a `tentaicle-server` coordinator binary. Keep authentication, signaling, transport, and terminal management in separate internal packages.

Provide these commands:

| Command | Behavior |
|---|---|
| `tentaicle login` | Print a browser approval URL and code; save the resulting device credential |
| `tentaicle logout` | Revoke this CLI credential and remove it locally |
| `tentaicle-tui` | Browse live machine and session inventory, create sessions, and attach or detach interactively |
| `tentaicle machines` | List owned machines, availability, and last-seen time |
| `tentaicle show agents [--all]` | List running agents in the local state tree, or include stopped enrollments with `--all` |
| `tentaicle connect [machine]` | Select a machine and existing session, or create a session |
| `tentaicle sessions <machine>` | List that machine’s sessions |
| `tentaicle attach <machine> <session> [--takeover]` | Attach directly to an existing session, optionally displacing the attached client |
| `tentaicle terminate <machine> <session>` | Explicitly terminate a remote session |
| `tentaicle local new [--name <name>]` | Create a session on this machine’s agent and attach to it |
| `tentaicle local sessions` | List this machine’s agent sessions |
| `tentaicle local attach <session> [--takeover]` | Attach to a session on this machine’s agent |
| `tentaicle agent enroll --name <name> [--replace]` | Use the signed-in account to approve enrollment through a browser and register this OS account; `--replace` supersedes an existing machine of that name |
| `tentaicle agent run` | Run the foreground agent |
| `tentaicle agent run [--name <machine>] --session <name> --agent <command>` | Create and attach to a named session with its own command, selecting the sole running local agent if the machine name is omitted |
| `tentaicle agent start [--inhibit-sleep]` / `stop` / `status` | Start the agent in the background, stop it, or report its state |
| `tentaicle machine revoke <machine>` | Disable the machine’s credential and remote access |
| `tentaicle devices` / `device revoke <id>` | List and revoke CLI credentials |
| `tentaicle doctor` | Diagnose coordinator, authentication, and ICE connectivity |

Use interactive selection when arguments are omitted in a terminal. Require explicit arguments in noninteractive use. Provide JSON output for listing commands.

Clients and agents need only the coordinator URL; the coordinator supplies ICE and TURN settings. Configuration precedence: command flags, `TENTAICLE_*` environment variables, then a per-user configuration file. Keep credentials separate with owner-only permissions; never place them in URLs, command arguments, or logs.

### Coordinator

Expose versioned HTTPS JSON APIs under `/v1` and authenticated WebSocket signaling.

The API supports browser approval requests, credential refresh/revocation, enrollment, machine discovery, and connection requests. WebSocket messages carry request IDs and explicit protocol versions, covering presence, session summaries, authorization grants, SDP, and ICE candidates.

Use SQLite with migrations and WAL mode on persistent storage. Store users, enrolled agents and their public keys, CLI devices, hashed opaque credentials, approval requests, and access-event metadata. Identify Google users by issuer and `sub`, not email.

Administrators manage the allow-list with `tentaicle-server users add <email>`, `users list`, and `users remove <user>`, run on the host through Systems Manager. An email entry matches only a Google ID token whose email is verified; on first login, the entry is bound to that account’s issuer and `sub`, and later email changes do not affect it. Removing a user revokes their CLI devices and agents.

Agents maintain outbound WebSocket connections. Heartbeats run every 15 seconds; mark a machine offline after 45 seconds without contact. Publish session summaries with ID, name, creation time, and attachment state (detached, attached locally, or attached remotely), without terminal contents. Reconnecting agents replace stale presence and session inventories.

The coordinator is a single instance for v1. Coordinator restarts preserve enrollment and credentials; agents reconnect with capped exponential backoff and jitter.

### Authentication and authorization

Implement an application-owned browser approval flow:

1. CLI or agent requests a short-lived approval transaction and receives a secret polling token plus a human-readable code.
2. The user opens the coordinator’s approval page on any browser, signs in with Google, and explicitly approves the displayed client or machine.
3. The requesting process polls using its secret. A CLI receives a dedicated revocable credential; an agent’s public key, submitted with its approval request, becomes registered.

Use Google’s server-side authorization-code flow with exact registered HTTPS callbacks, state, nonce, secure browser sessions, and validated ID tokens. Request only identity scopes. This approval mechanism is our own; do not assume Google supports device authorization for this use case.

Google's publishing status and test-user list are not an authorization boundary. Google permits accounts outside that list to authenticate when only basic identity scopes are requested, including the scopes Tentaicle uses; see [Google's audience rules](https://support.google.com/cloud/answer/15549945). Immediately after validating the Google response at the OAuth callback, check the verified identity against Tentaicle's own administrator-managed allow-list. Reject an unapproved account before creating an authorized browser session, allowing approval, enrolling an agent, or issuing any CLI credential. Do not create an allowed user automatically from a successful Google login. An empty allow-list permits nobody.

Recheck the user's enabled status when approving a pending transaction, issuing or refreshing credentials, listing machines, requesting connections, and renewing leases. Browser sessions and device credentials must not retain authorization after the user is removed. Pending-transaction creation and polling are limited bootstrap endpoints: they remain rate-limited and expose no machine inventory or credential until an authorized user explicitly approves the bound request.

Use `/v1/auth/google/callback` under the configured public HTTPS registry origin as the OAuth callback. Register its exact URL with Google, including a non-default port if configured; for example, `https://registry.example.com:43817/v1/auth/google/callback`.

Approval codes expire after 10 minutes and are single-use. Rate-limit creation, code entry, and polling. Browser approval must require an explicit action protected against CSRF.

CLI devices receive short-lived access tokens and rotating opaque refresh credentials. Store refresh credentials hashed on the server. Reuse of a rotated refresh credential revokes that device’s credential family, except that the immediately previous credential is accepted once within 60 seconds of rotation if its replacement has not been used, so a lost refresh response does not revoke the device.

Agents do not use refresh credentials. At enrollment, the agent generates an Ed25519 key pair, keeps the private key in its state directory with owner-only permissions, and registers the public key. The agent authenticates each WebSocket connection and access-token request by signing a coordinator-issued nonce. Agent credentials do not expire from inactivity; they end only by revocation. This keeps an unattended agent from stranding itself through a failed rotation.

Each agent belongs to one user and one local OS account. Machine names are unique per user. Enrolling with an existing name fails unless `--replace` is given, which revokes the previous agent’s key once the new enrollment is approved; the approval page states that an existing machine will be replaced. Agents can publish their own state and accept authorized connections; they cannot enumerate or control other machines.

For every connection, issue a signed, single-use grant bound to the user, CLI device, target agent, connection ID, the CLI’s DTLS certificate fingerprint, requested action, and expiry. The agent verifies it, allowing 60 seconds of clock skew, and checks that the fingerprint matches the connected peer’s DTLS certificate before exposing terminal operations. A grant therefore cannot be reused on another connection.

The coordinator signs grants and leases with an Ed25519 key held in AWS Secrets Manager, separate from TLS. It publishes a current and a next public key with key IDs; signatures carry the key ID. Agents fetch the key set over HTTPS at enrollment and refresh it on each authenticated WebSocket connection, so keys rotate without re-enrollment.

Trust the coordinator as the authorization authority: access depends on Google sign-in by an allowed user and a valid coordinator credential. WebRTC encryption and authenticated signaling protect connections. A compromised coordinator could grant itself access; independent peer-key pinning is outside v1.

Push revocation to connected agents immediately. Renew active connection authorization every 30 seconds with a 90-second lease: the CLI requests a signed lease bound to the connection ID and CLI device from the coordinator and sends it over the data channel, and the agent verifies it. Renewal therefore does not depend on the agent’s own coordinator connection. The coordinator refuses renewal after revocation. If renewal fails, detach remote clients at lease expiry while retaining local shells. Revoking an enrolled agent disables its registered key.

### First use and migration from test credentials

Google sign-in is the identity used for both registry access and authorization to a user's enrolled remotes. Sign-in alone does not grant access to another user's machines. Keep the administrator allow-list above; enrollment is not open registration for every Google account.

On the local desktop, `tentaicle login --registry https://registry.example.com` starts browser approval and automatically stores that client's revocable credential. Later `machines` and `connect` commands use the saved registry and credential without token-file arguments. Signing in on another desktop gives access to the same owned machines after approving that desktop; no per-remote key transfer or pairing is needed.

On the remote, run `tentaicle login --registry https://registry.example.com` and approve that login. First startup with `tentaicle agent run --name office-pc --program /bin/bash -- -l` uses the saved login to enroll a locally generated agent key. The coordinator verifies the active client credential and binds the key and machine name to its Google account in one transaction. For remotes without a client login, `agent enroll` accepts explicit `--registry` and `--approver-email` flags and uses browser approval. The browser transaction binds the approver's account to the public key and requested name. Only the initiating process's separate polling token retrieves its result.

After approval, save the agent identity and assigned name locally. Subsequent startup reuses it without Google interaction, manual registry edits, or changing the account's OS hostname. An explicitly supplied name must match the enrolled identity; do not silently rename or replace a machine. A duplicate name requires explicit `--replace` enrollment and browser approval before revoking the old identity. A rejected or revoked identity must not trigger silent replacement or fall back to test credentials.

Use publicly trusted HTTPS for the registry and approval pages, so peers need only the registry URL and do not need a copied CA file. Keep Google's OAuth client secret and the coordinator's grant-signing private key on the coordinator. Google identity tokens are validated there, including signature, issuer, audience, expiry, and nonce. The remote receives connection grants rather than the client's Google tokens. Google identity scopes provide sign-in only; do not request access to mail, Drive, or other account data. Follow [Google's OpenID Connect guidance](https://developers.google.com/identity/openid-connect/openid-connect) and [server-side authorization-code flow](https://developers.google.com/identity/protocols/oauth2/web-server).

Credentials still exist, but Tentaicle generates, stores, refreshes, and revokes them automatically. No user copies `agent.token`, `client.token`, private keys, or `ca.crt` between machines in this flow. Keep state, OAuth credentials, TURN secrets, private keys, private registry configuration, and terminal recordings outside the repository. Grant-signing keys and TLS keys remain separate. The coordinator remains the trusted authorization authority described above.

This flow is implemented by the separate `serve` coordinator and documented in [the Google-auth deployment guide](docs/google-auth.md). Tests cover browser approval with a local identity provider, persistent identity storage, role restrictions, per-connection grants bound to actual DTLS certificates, lease expiry, refresh recovery, and revocation. The coordinator can load private current and next signing keys from disk. The AWS deployment fetches those files using Secrets Manager and the instance role. Keep `probe-init` and `probe` as explicit test mode and never reinterpret a test token as a Google-authenticated identity.

### Transport

Use Pion’s reliable, ordered WebRTC data channels with ICE and authenticated coordinator signaling. Mandatory DTLS encrypts every channel end to end, including through TURN; add no second encryption layer. Use only pure-Go cryptography (no OpenSSL or cgo).

The CLI sends its grant as the first frame; the agent accepts no other frames until the grant verifies.

Define one versioned application channel carrying bounded frames, each tagged with a stream type so later features (such as file transfer) need no protocol version change. Frames cover:

- Session creation and attachment.
- Terminal input and sequenced output.
- Terminal resize.
- Detach, termination, exit status, errors, and heartbeat.

Keep terminal bytes as bytes; do not reinterpret their encoding. Chunk payloads to at most 16 KiB and bound queues. Isolate WebRTC backpressure from PTY reading so slow clients cannot exhaust agent memory.

Attempt ICE connection establishment for 30 seconds, then return an actionable failure. Include an explicit relay-only diagnostic option and report whether the chosen path is direct or relayed.

Configure STUN/TURN URLs and credentials only on the coordinator. It returns the ICE server list and TURN credentials with each connection grant, to both the CLI and the agent. Support shared-secret-generated expiring credentials (default lifetime 24 hours; a relayed connection outliving them reconnects with fresh credentials) and static credentials. Require the operator to select the mode; prefer shared-secret mode, because static credentials are handed to every client. Verify the existing server’s supported transports and authentication before deployment acceptance.

## Terminal and platform behavior

Create each session with a PTY, the account’s configured login shell, and its home directory as the starting directory.

Start sessions from a minimal environment: `HOME`, `USER`, `LOGNAME`, `SHELL`, a default `PATH`, and `TERM` and locale variables supplied by the creating client; the login shell’s profile provides the rest. Do not inherit the agent’s environment, so values such as `SSH_AUTH_SOCK`, `DISPLAY`, and `DBUS_SESSION_BUS_ADDRESS` from wherever the agent was started do not leak into sessions. Set `TENTAICLE_SESSION` to the session ID so the CLI warns before nesting sessions. Document that a session keeps the `TERM` it was created with; attaching from a different terminal type may render imperfectly. No agent-managed account switching or root execution. Users may invoke ordinary `sudo` inside the shell.

Support multiple sessions per machine, with a default limit of eight. Sessions have an ID and an optional user-supplied name; commands accept either. Allow one attached client per session, local or remote; reject additional attachments with a clear “already attached” response that offers takeover. With `--takeover` (or confirmation in interactive `connect`, which shows each session’s attachment state), an authorized client of the same user displaces the attached client, which is told it was taken over and detached. Takeover lets a user recover a session held by a dead client without waiting for its reconnect window, or one left attached in a local terminal.

Place the local terminal into raw mode while attached and always restore its state on exit or failure. Propagate window sizes and resize events. Deliver Ctrl-C through the PTY. Reserve `Ctrl-B` followed by `d` for detach and `r` for redraw, with an escaping mechanism for literal input.

Keep disconnected shells running until explicit termination, shell exit, or agent shutdown. Disable automatic idle expiry by default.

Maintain a 1 MiB in-memory output ring per session with monotonic byte offsets:

- On transport loss, attempt reconnection for up to 60 seconds. The agent releases a remote attachment after the same window.
- A reconnecting client requests output after its last received offset.
- A new attachment receives the retained output.
- Report truncation visibly when older output has been discarded.
- Input frames carry per-attachment sequence numbers; the agent acknowledges the last sequence written to the PTY. On reconnect, the agent reports its last applied sequence and the client resends only later frames, so input is neither duplicated nor lost. Bound unacknowledged input to 64 KiB and stop reading local input, other than the detach escape, while reconnecting.
- When replaying retained output, the client strips sequences that make the local terminal reply or act, such as status and cursor-position reports, device-attribute queries, color and setting queries, window reports, and OSC 52 clipboard writes. The filter handles sequences split across chunks. Live output is not filtered.
- After every attachment, and on redraw, the agent briefly changes the PTY size and restores it, because the kernel signals only actual size changes. This prompts full-screen applications to redraw. Exact screen reconstruction is outside v1.

Session termination sends a graceful termination signal, then force-kills remaining session processes after five seconds. Agent shutdown terminates its sessions and reaps children. Retain exited-session metadata and buffered output for ten minutes so reconnecting clients can observe exit status.

Run the agent as a background process, as tmux does; install no systemd units, LaunchAgents, or system services. The user logs in once and runs `tentaicle agent start`, which re-executes the binary in a new session (`setsid`) with no controlling terminal and standard streams redirected, so it survives SSH disconnect and logout. Go cannot safely `fork` without `exec`, so use re-execution rather than a classic double fork.

- Hold an exclusive lock and PID file in each agent identity's state directory so only one process runs that identity; `agent stop` and `agent status` use it.
- Write logs to a size-bounded, rotated file in the state directory with owner-only permissions.
- The agent does not restart after a crash and does not start at boot; the user logs in and runs `agent start` again. Previous sessions are gone, as with any agent restart.
- On Linux, logout survival requires logind’s `KillUserProcesses=no`, the default on most distributions. `agent start` and `tentaicle doctor` read the setting from logind and warn when it is enabled.
- On macOS, the agent survives SSH disconnect; survival of GUI logout is not promised.

Build and test Linux and macOS binaries for amd64 and arm64. Provide release archives, checksums, and installation instructions.

### Local attachment

Users can create and attach to agent sessions on the machine itself, as with tmux, so work started locally can be resumed remotely and vice versa. A shell in an ordinary terminal window is not an agent session and cannot be attached remotely.

- The agent listens on a Unix socket in its state directory (`~/.local/state/tentaicle` on Linux, `~/Library/Application Support/tentaicle` on macOS) with owner-only permissions, and recreates the socket if it is removed. Do not use `$XDG_RUNTIME_DIR` or `/tmp`: logind deletes the runtime directory when the user’s last session ends, and temporary-file cleaners remove old sockets. It verifies the connecting process’s UID with `SO_PEERCRED` on Linux and `LOCAL_PEERCRED` on macOS, and rejects other users.
- Local clients use the same terminal frames as remote clients, without grants, leases, or the coordinator; local attachment works while the coordinator is unreachable.
- Local and remote attachments share the session limit, the single-attachment rule, takeover, replay, and replay filtering.
- Closing the local terminal detaches; the session keeps running.

### Sleep inhibition

With `agent start --inhibit-sleep` or the equivalent configuration setting, the agent prevents idle system sleep while it runs. It is off by default.

- On Linux, hold a logind `sleep` inhibitor lock in block mode over D-Bus, using a pure-Go client. Do not inhibit `idle`: some desktops treat that as user activity and never lock the screen.
- On macOS, run `caffeinate -i -w <agent pid>` as a child process, since the native power-assertion API requires cgo. This permits display sleep and screen locking.
- Inhibition does not override lid close, forced suspend, or administrator power policy.
- `agent status` and `tentaicle doctor` report whether inhibition is active, and warn when it was requested but could not be acquired.

## Deployment, operations, and milestones

### AWS deployment

Use Terraform to provision one EC2 instance, an Elastic IP referenced by the Route 53 record, encrypted persistent EBS storage, security groups, an instance role, and scheduled EBS snapshots.

Defaults:

- AWS region `us-west-2`, configurable.
- Ubuntu LTS on a small amd64 instance.
- Existing Route 53 hosted zone and a supplied coordinator hostname.
- Public HTTPS on port 443; port 80 only for certificate issuance and redirect.
- Administration through AWS Systems Manager; no public SSH.
- Caddy for TLS and reverse proxying.
- Coordinator container stored in Amazon ECR and pinned to a release image digest.
- SQLite stored on a separately mounted data volume retained on instance termination.

Terraform accepts references to runtime secrets; do not put Google, TURN, or signing secrets in Terraform variables or state. Fetch secrets through the instance role from AWS Secrets Manager.

`tentaicle-server keygen` generates a grant-signing key in the format stored in Secrets Manager. Rotate it by adding the new key as “next,” waiting until agents have reconnected and fetched the key set, then promoting it to “current” and retiring the old key.

### Release pipeline

GitHub Actions builds, tests, and publishes each tagged release:

- `tentaicle` binaries for Linux and macOS on amd64 and arm64, with checksums, published as GitHub release archives.
- The `tentaicle-server` container image, pushed to ECR. Terraform deploys a release by its image digest.

Create daily SQLite online backups and retain seven daily copies on the data volume. Snapshot the volume daily with seven-day retention. Document and test restoration onto a replacement host.

Expose liveness and readiness endpoints. Emit structured logs and counters for login failures, online agents, connection attempts, relay selection, disconnects, and authorization failures. Record access events for 30 days. Never record terminal contents or credentials.

Document initial Google OAuth setup (a Web application client; an Internal consent screen when all users share a Google Workspace), allow-list management, DNS, secret provisioning, signing-key rotation, TURN compatibility checks, upgrades, backup restoration, and device revocation. Restrict the deployment to explicitly allowed users.

### Implementation sequence

1. **Transport proof:** Establish Go-to-Go data channels with local signaling; verify direct and forced TURN connections using the existing server.
2. **Identity and coordination:** Implement Google approval, device credentials, enrollment, discovery, signaling, and authorization grants.
3. **Interactive terminal:** Add PTYs, session selection and naming, local attachment, input/output, resize, detach, and exit handling.
4. **Recovery and access control:** Add bounded replay with query filtering, reconnect with input sequencing, takeover, backpressure, revocation leases, and process cleanup.
5. **Distribution and AWS:** Add background agent mode, sleep inhibition, the release pipeline, Terraform, HTTPS, backups, diagnostics, and operator documentation.

Each milestone includes its relevant automated tests. Complete the TURN proof before building features that depend on deployment connectivity.

### Transport prototype progress

The local Linux prototype has passed STUN binding checks and bidirectional WebRTC data-channel exchanges over both a direct host path and a forced TURN relay path using a locally built coturn server. Both peers reported relay candidates for the forced-relay test, and Unicode messages arrived in both directions. A loopback integration test also verifies a 16 KiB binary payload in both directions. Build, ordinary tests, race tests, and `go vet` pass on the local Linux amd64 host.

The message probe supports loopback HTTP signaling and an authenticated TLS WebSocket registry. A separate foreground `tentaicle` CLI now connects to an agent-selected program in a PTY, with raw terminal I/O, resize, exit status, bounded transport backpressure, and process cleanup. The registry rejects connections whose requested mode does not match the agent's advertised message or terminal mode. The agent starts its configured executable only after authenticated signaling and a valid terminal-start frame; the client cannot select another executable. Terminal contents are never logged.

The scoped-token registry prototype restricts discovery and connections to the same configured user and keeps live presence and signaling in memory. The Google-authenticated coordinator adds durable SQLite identities, independent allow-list checks at the Google callback and authorization boundaries, agent nonce signatures, rotating client credentials, grants bound to actual DTLS certificates, and revocation leases. Terminal integration tests use real Pion peers and PTYs to check Ctrl-C, resize, Unicode, slow-output backpressure, exit status, environment construction, cleanup, and restoration on connection loss. Both registry modes preserve one shell across detach and transport loss, re-register to accept another client, and retain up to 1 MiB of terminal output in memory and replay text with selected display controls. Explicit program exit starts a fresh program on the next attachment. Later implementation added named sessions and automatic client recovery with input sequencing.

These checks prove the local transport wiring; internet NAT traversal, the existing AWS TURN server, and macOS runtime compatibility still require validation before milestone 1 is complete.

## Validation and acceptance

Use unit tests for authorization, credential rotation, approval expiry, protocol bounds, replay offsets, replay filtering, input sequencing, DTLS fingerprint binding, local socket peer-UID checks, agent key authentication, grant and lease signing-key rotation, the refresh grace window, session environment construction, and session ownership. Use integration tests with a fake identity provider, a real coordinator, two Pion peers, and a local TURN server.

Acceptance requires:

- Headless CLI login and agent enrollment approved in another device’s browser.
- First agent startup accepts a name, uses the saved client login for enrollment, and saves a separate agent identity. Browser approval supports agent-only enrollment and explicit replacement. Later startups reuse the agent identity.
- Expired or reused approval codes, an incorrect polling secret, a substituted public key or name, and browser approval without CSRF protection are rejected.
- Forged Google identity tokens and tokens with the wrong issuer, audience, nonce, or expiry are rejected.
- Owned machines listed correctly; other users cannot discover or access them.
- Interactive shells work on Linux and macOS, including Unicode, Ctrl-C, resizing, and terminal-state restoration.
- Direct and forced-relay connections both pass against the deployment’s TURN server.
- Disconnect and reattach preserve a running shell without duplicating or losing input.
- Replayed output containing terminal queries produces no input to the remote shell.
- Output overflow, slow clients, and continuous detached output keep memory bounded.
- Concurrent attachment is rejected consistently; takeover detaches the previous client.
- A session created locally can be detached, attached remotely, and attached locally again, with takeover working in both directions.
- Another local user cannot connect to the agent’s socket.
- With sleep inhibition enabled, the machine does not idle-sleep while the agent runs on Linux and macOS, the screen still locks on its idle timer, and inhibition ends when the agent stops.
- A lost refresh response does not revoke a CLI device; an agent stays enrolled across coordinator and network outages of any length.
- Enrolling an existing machine name fails without `--replace`; with it, the previous agent is revoked.
- Grant and lease signatures verify across a coordinator signing-key rotation; leases signed by an unknown key, or for another connection, are rejected.
- Session listings show attachment state; full-screen applications redraw after attaching.
- Sessions do not inherit the agent’s environment.
- Expired, replayed, revoked, wrong-agent, and wrong-user grants are rejected.
- A grant presented on a connection whose DTLS fingerprint does not match is rejected.
- A Google account not on the allow-list cannot log in, enroll, or connect.
- A valid Google identity outside Tentaicle's allow-list is rejected at the OAuth callback before any authorized browser session, device credential, or agent enrollment is created, even when Google allows that account to authenticate in Testing mode.
- An empty allow-list denies everyone; removal between Google login and transaction approval or credential issuance denies approval and issuance.
- Credential revocation disconnects active clients within 90 seconds even if a push is lost.
- The agent survives SSH disconnect and logout on Linux with `KillUserProcesses=no`, and on macOS after SSH disconnect.
- Coordinator restart preserves enrollment; agent restart clearly invalidates previous sessions.
- Backup restoration recovers users, enrollment, and credentials.
- A clean AWS deployment can be reproduced from Terraform and documented setup inputs.
- The coordinator keeps its address and DNS name across instance stop and start.
- An allow-listed email is bound to its Google account on first login; an unverified email does not match.
- Clients and agents connect, including through TURN, with only the coordinator URL configured.

Defer file transfer, remote-command automation, team sharing, Windows, browser terminals, independent peer authentication, service-manager integration (systemd user units with lingering, LaunchAgents) for crash restart and boot start, support for networks that allow only web ports (TURN over TLS on 443), exact terminal screen restoration, and high availability until after this release.

Accepted v1 limitations: a client whose transport is lost for more than 60 seconds, such as a laptop sleeping, exits and the user reattaches manually. Stopping or restarting the agent from a remote session, including to upgrade it, ends the connection and leaves the machine offline until someone logs in locally and runs `agent start`.
