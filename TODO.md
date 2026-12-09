# Tentaicle checkpoint — 2026-12-01

## Goal

Use Google sign-in to access the registry and the user's enrolled remotes,
without manually copying agent keys, client tokens, or CA files between machines.
Choose a remote's name on first startup, approve enrollment from another device's
browser, and reconnect to the same running shell after detaching.

The registry must enforce its own administrator-managed allow-list and machine
ownership. Google's Testing status and test-user list are not access control.
An empty Tentaicle allow-list must deny everyone.

## Implemented and checked locally

- [x] Persistent PTY sessions; Ctrl-B then `d` detaches without exiting the shell.
- [x] Bounded, in-memory terminal replay with display controls and filtering for terminal queries.
- [x] Google authorization-code login with state, nonce, PKCE, and verified ID
  tokens; reject unlisted identities at the callback before issuing credentials.
- [x] Browser approval for desktop clients and named remote enrollment, including
  headless approval from a different computer or phone.
- [x] SQLite identities and administrator `users add`, `list`, and `remove` commands.
- [x] Remote-generated Ed25519 keys; agent authentication with signed single-use
  challenges. Private keys remain on the remote.
- [x] Automatically stored client credentials, refresh rotation and lost-response
  recovery, logout, device revocation, and machine revocation.
- [x] Per-connection signed grants bound to user, device, agent, connection ID,
  action, and the connected client's actual DTLS certificate fingerprint.
- [x] Signed lease renewal every 30 seconds; authorization expires within at most
  90 seconds without renewal. Replays and clock skew cannot extend that deadline.
- [x] Explicit separation of Google mode (`serve`, `/v1/signal`) and the old
  token-based test mode (`probe`, `/v1/probe/signal`); no silent fallback.
- [x] Linux/macOS archives for amd64 and arm64 rebuilt and checksums verified.
- [x] Race tests, static checks, binary smoke checks, and secret scans passed.
  Vulnerability scanning reported no reachable vulnerabilities after updating
  the existing DNS-parser dependency. Builds used Go 1.27.4.

Authentication tests use a local identity provider and generated keys. Live
Google sign-in, deployment behavior, and macOS runtime behavior are not yet
verified. The Google-authenticated coordinator has not been deployed.

## Last confirmed infrastructure state

- [x] A separate Google Cloud project and Web application OAuth client were
  created. The consent configuration is External/Testing, with the operator's
  account added as a Google test user.
- [x] The OAuth callback was registered at the chosen registry's HTTPS origin on
  port 43817, with path `/v1/auth/google/callback`. Credentials were downloaded;
  keep their contents and private location outside this repository.
- [x] An existing Nginx website uses ports 80/443 and already has a valid public
  certificate for the registry hostname. Keep its configuration and OAuth client
  separate from Tentaicle's. No DNS changes were needed.
- [x] A separate Nginx listener now terminates public HTTPS on port 43817 and
  proxies to the old token registry over verified HTTPS at `127.0.0.1:43816`.
  Its service is `tentaicle-registry-backend.service`.
- [x] The old direct public listener, `tentaicle-probe-registry.service`, was
  stopped during that cutover. Nginx configuration validation passed.
- [x] External `/healthz` returned HTTP 200 from the desktop with ordinary TLS
  verification and no custom CA file.
- [x] Coturn is configured for the initial STUN-only experiment on UDP 43818.
  Internet TURN relay testing is still pending.

The interim token backend still uses the original seven-day test certificate.
Check its expiry before relying on it for rollback. The new Google backend will
use loopback HTTP behind Nginx and will not depend on that test certificate.

## Resume here: deploy and verify Google authentication

Follow [the deployment guide](docs/google-auth.md) one step at a time. The user
enters their own SSH credentials and performs EC2 changes; do not assume access
to their SSH identity file or secrets. Read-only external health checks can run
from this desktop.

1. [ ] Upload the rebuilt `tentaicle-probe-linux-amd64.tar.gz` and `SHA256SUMS`
   from `bin/releases/` to EC2 and verify them. **This was the last instruction
   given; upload and verification have not been confirmed.** The legacy archive
   name contains all three executables. Build artifacts are ignored by Git;
   rebuild with `scripts/build-test-archives.sh` if they are missing.
2. [ ] Extract and install the new executables in `/opt/tentaicle`. Stage and
   rename replacements atomically so already running binaries remain intact.
3. [ ] Create private service-owned directories `/var/lib/tentaicle/auth` and
   `/var/lib/tentaicle/auth/state`, both mode 700.
4. [ ] Securely install the downloaded Google client JSON on the coordinator
   only, owned by `tentaicle:tentaicle`, mode 600. Generate a separate private
   grant-signing key with `tentaicle-server keygen`; do not overwrite an existing
   key or commit either file.
5. [ ] Write the private coordinator configuration with the exact public HTTPS
   origin, credential/key paths, and the existing STUN settings. Confirm its
   callback URL exactly matches the Google client's registered redirect URI.
6. [ ] Add the operator's Google email to **Tentaicle's own allow-list** using
   `tentaicle-server users add`. Run administration as the `tentaicle` service
   account so SQLite files retain the correct ownership.
7. [ ] Install and start `tentaicle-registry.service` on loopback HTTP
   `127.0.0.1:43815`, alongside the old test backend. Verify its local health.
8. [ ] Back up the Tentaicle Nginx configuration outside included directories.
   Switch both upstream locations to `http://127.0.0.1:43815` and remove the old
   `proxy_ssl_*` settings. Keep public TLS, WebSocket forwarding, and authentication
   callback log suppression. Validate before reloading. See
   [the Nginx example](deploy/nginx/tentaicle.conf.example).
9. [ ] Verify public HTTPS from EC2 and the desktop, and confirm the existing
   website still works. Keep the test backend available for rollback while valid.
10. [ ] Install the updated desktop/remote CLI. Clear test-token/CA environment
    settings, run `tentaicle login`, and complete browser approval with the allowed
    Google account.
11. [ ] Start a regular-user agent with `--name <chosen-name> --program /bin/bash
    -- -l`, approve its enrollment, list it with `machines`, and connect. No
    manually copied agent token, private key, or CA file should be needed.
12. [ ] Verify live rejection of a Google account outside Tentaicle's allow-list,
    even if Google authenticates it. Verify logout/revocation and that another
    account cannot list or connect to the operator's machines.
13. [ ] Verify Ctrl-B then `d`, reattachment to the same shell, and agent reuse of
    saved enrollment after restart. Agent restart itself ends existing shells.
14. [ ] After successful migration, retire the old token backend and credentials.
    Confirm certificate renewal reloads Nginx and the new registry starts after
    an EC2 reboot. Keep secrets and database backups outside Git.

## Subsequent goals

- [ ] Test two genuinely separate networks and forced TURN relay on the deployed
  setup; add relay ports and credentials when enabling that test.
- [ ] Validate macOS runtime behavior; cross-compilation alone is insufficient.
- [ ] Add automated, consistent SQLite backups and test restoration.
- [ ] Add AWS Secrets Manager integration and current/next signing-key rotation.
  The current implementation uses one signing key in a private file.
- [ ] Add durable access-event metadata without terminal contents or credentials.
- [ ] Continue the remaining [implementation plan](PLAN.md): background agent
  management, multiple sessions, local attachment, takeover, automatic client
  reconnect with input sequencing/output offsets, and deployment automation.
