# Google sign-in and remote enrollment

The Google-authenticated coordinator uses a separate SQLite identity database and
`/v1/signal`. The existing `probe` coordinator and `/v1/probe/signal` remain a
separate test mode. Test tokens cannot authenticate to the new coordinator.

This implements browser approval, an administrator-managed allow-list, persistent
client and agent identities, revocation, and signed terminal connection grants.
Real Google sign-in must be checked after deployment; ordinary tests use a local
identity provider and generated signing keys without production credentials.

## Google project and public HTTPS

Create a Google Cloud project and configure Google Auth Platform with a Web
application OAuth client. Register the exact redirect URI:

```text
https://registry.example.com:43817/v1/auth/google/callback
```

Replace the example hostname with the actual registry hostname. Keep the port
and callback path identical in Google and the coordinator's `public_url`.
Download the Web client's JSON outside the source repository. It must include
that redirect URI. Only the coordinator needs this file.

Request only `openid` and `email`. Google permits accounts outside its test-user
list to authenticate when only identity scopes are requested, even in Testing
mode. Tentaicle therefore verifies the Google token and checks its own allow-list
at the callback, before presenting approval or issuing a device credential. An
empty allow-list permits nobody. See [Google's audience rules](https://support.google.com/cloud/answer/15549945).

Use a publicly trusted certificate on the public HTTPS listener. An existing
Nginx website may keep ports 80/443 while a separate Tentaicle server block uses
43817 and the same hostname certificate. Keep the Google OAuth client separate
from any other application's client.

## Prepare the coordinator on Ubuntu

These examples assume a `tentaicle` system account with a matching group. The
agent itself runs as the interactive user's ordinary account.

From the repository root, build the coordinator deployment package with
`./deploy/package.sh bin/deploy`. The script targets Linux amd64 by default.
Set `GOARCH=arm64` for Graviton. It produces the standalone
`tentaicle-server` executable and the `tentaicle.service` and
`tentaicle-probe.service` systemd units. Build the CLI separately with
`./scripts/build.sh` on each client platform, or use
the [platform archives](ec2-registry-test.md#2-copy-the-existing-binaries).

Transfer the coordinator package using your existing SSH access. As root on
the coordinator, run these commands from the directory containing the transfer:

```sh
install -d -m 755 /opt/tentaicle
install -m 755 tentaicle-server /opt/tentaicle/tentaicle-server.new
mv -f /opt/tentaicle/tentaicle-server.new /opt/tentaicle/tentaicle-server
install -m 644 tentaicle.service /etc/systemd/system/tentaicle-registry.service
```

Keep the working token registry available for rollback while migrating.

As root on the coordinator:

```sh
install -d -o tentaicle -g tentaicle -m 700 \
  /var/lib/tentaicle/auth /var/lib/tentaicle/auth/state
```

Place the downloaded Google client JSON at
`/var/lib/tentaicle/auth/google-client.json`, owned by `tentaicle:tentaicle` with
mode 600. Do not paste its contents into chat, commit it, or distribute it to
clients or agents.

Generate a new signing key as the service user; this refuses to overwrite a key:

```sh
runuser -u tentaicle -- /opt/tentaicle/tentaicle-server keygen \
  --out /var/lib/tentaicle/auth/grant-signing.key
```

Create `/var/lib/tentaicle/auth/coordinator.json`, substituting the actual host:

```json
{
  "public_url": "https://registry.example.com:43817",
  "google_credentials_file": "/var/lib/tentaicle/auth/google-client.json",
  "signing_key_file": "/var/lib/tentaicle/auth/grant-signing.key",
  "ice_servers": [
    {"urls": ["stun:registry.example.com:43818"]}
  ]
}
```

```sh
chown tentaicle:tentaicle /var/lib/tentaicle/auth/coordinator.json
chmod 600 /var/lib/tentaicle/auth/coordinator.json
```

For TURN, each ICE entry may also contain `username` and `credential`; those
values are private and must remain outside the repository. STUN-only settings
retain the direct-connectivity limitations of the original experiment.

Once the installed registry binary and systemd unit support ICE reloads, edit
`ice_servers` and run `systemctl reload tentaicle-registry` (use the installed
unit name). Check the service journal for `Reloaded ICE configuration`. New
signaling connections receive the updated list, and active terminal
attachments stay connected. Agents receive the updated list when they next
register. Changes to other coordinator settings require a restart.

Add your Google email to Tentaicle's own allow-list. Run administration as the
service user so the database and SQLite sidecars retain the correct ownership:

```sh
runuser -u tentaicle -- /opt/tentaicle/tentaicle-server users add \
  --state-dir /var/lib/tentaicle/auth/state YOUR_GOOGLE_EMAIL

runuser -u tentaicle -- /opt/tentaicle/tentaicle-server users list \
  --state-dir /var/lib/tentaicle/auth/state
```

The entry binds to Google's issuer and stable account subject on first login.
Email changes do not transfer that identity to another Google account.

### Invite users as a registry administrator

On the coordinator, grant administrator access to an enabled Google account
using its email:

```sh
runuser -u tentaicle -- /opt/tentaicle/tentaicle-server users grant-admin \
  --state-dir /var/lib/tentaicle/auth/state admin@example.com
```

From a desktop signed in as that administrator, add a Google account:

```sh
./tentaicle users add person@example.com
```

The person can then sign in and enroll their own remotes. This command
enables ordinary user access. Grant administrator access on the coordinator.
Use `tentaicle-server users list` to see which accounts have the role.

## Start alongside the test backend

Use a new loopback port, **43815**, while the interim TLS test backend remains on
43816. Do not add an inbound security-group rule for either backend port.

Enable the [packaged unit](../deploy/systemd/tentaicle.service) installed above.

```sh
systemctl daemon-reload
systemctl enable tentaicle-registry
systemctl restart tentaicle-registry
systemctl status tentaicle-registry --no-pager
curl --fail http://127.0.0.1:43815/healthz
```

The health check returns HTTP 200 with an empty body. `serve` refuses non-loopback
listeners; Nginx terminates public HTTPS. The new backend does not depend on the
test CA's seven-day certificate.

For host replacement, preserve `/var/lib/tentaicle/auth`, including the
signing key and identity database. Stop the coordinator before copying the
directory, or use SQLite's online backup command for `registry.sqlite`. Keep
the backup private and restore the files with service-user ownership, mode 0600
for private files, and mode 0700 for private directories.

## Switch the Tentaicle Nginx listener

Use [the Nginx example](../deploy/nginx/tentaicle.conf.example), replacing its
example hostname and certificate paths. Keep the existing website's server
blocks intact. It supports WebSocket upgrades and does not log authentication
callback requests, which contain OAuth authorization codes.

If migrating the interim configuration from the guided setup, back it up outside
Nginx's included directories. Both `proxy_pass` lines change from
`https://127.0.0.1:43816` to `http://127.0.0.1:43815`; remove the `proxy_ssl_*`
directives, which belonged to the old TLS backend. Keep public HTTPS enabled.

```sh
cp /etc/nginx/sites-available/tentaicle /root/tentaicle.before-google.conf
```

After editing, validate before reloading:

```sh
nginx -t
systemctl reload nginx
curl --fail https://registry.example.com:43817/healthz
```

Check external HTTPS without `--cacert` from the desktop as well. Keep the test
backend running until Google login, enrollment, connection, and rejection of an
unlisted account have been checked. Rollback restores the saved Nginx file,
validates with `nginx -t`, and reloads Nginx. The test backend retains its original
tokens and seven-day certificate; rollback is available only while that
certificate remains valid.

## Desktop login and first remote startup

Stop any existing test agent before replacing it; restarting an agent ends its
old shells. Install the updated `tentaicle` on both peers. Omit `--token-file` and
unset `TENTAICLE_TOKEN_FILE` and test-only CA settings when using Google login.

On the desktop:

```sh
unset TENTAICLE_TOKEN_FILE TENTAICLE_REGISTRY_CA
./tentaicle login --registry https://registry.example.com:43817
```

The CLI prints a URL and code. Open the URL, enter the code, sign in with the
allow-listed Google account, check the device label and code, and click Approve.
The CLI saves its identity automatically; no token or CA file is transferred.

On the remote, run the same login as the OS account whose shell you want to
expose. After approving the login in your browser, start the named agent:

```sh
unset TENTAICLE_TOKEN_FILE TENTAICLE_REGISTRY_CA
./tentaicle login --registry https://registry.example.com:43817
./tentaicle agent run --name office-pc --program /bin/bash -- -l
```

To start Codex directly when a client connects, use
`./tentaicle agent run --name office-pc --agent codex`. Bash loads the remote
account's login profile, including any aliases it defines or sources. See
[Launch an agent command directly](terminal-test.md#launch-an-agent-command-directly).

On first enrollment, the agent uses the saved login for the registry and asks
that registry which Google account is signed in. The coordinator checks that
account during browser approval. If you select the wrong Google account,
reopen the approval page and use the same code with the intended account before
the code expires.

First startup generates an Ed25519 key locally and prints another approval URL
and code. Open it in the same browser you used for login so Google can reuse
your session. Check the Google account, machine name, and code before approval.
The coordinator enrolls the public key. The private key stays on the remote.
The agent then waits for a connection.
`agent enroll --name office-pc` enrolls without starting a program. For a remote
where you want to store only its agent identity, use the explicit enrollment
flags:

```sh
./tentaicle agent enroll --registry https://registry.example.com:43817 \
  --name office-pc --approver-email you@example.com
```

On the desktop, using the saved registry and identity:

```sh
./tentaicle machines
./tentaicle connect office-pc
```

Ctrl-B then `d` detaches without exiting the remote shell. Reconnect with the same
command. Later agent starts reuse the saved identity for the chosen name:

```sh
./tentaicle agent run --name office-pc --program /bin/bash -- -l
```

Each name has its own local agent identity. Use different names to run
multiple agents under one OS account. With one saved default identity,
`agent run` can infer the name. With several, supply `--name`.
To replace an existing machine, use
`agent enroll --name office-pc --replace` and explicitly
approve the replacement warning. Rejected or revoked identities do not fall back
to test tokens or silently enroll again.

When upgrading, install the updated coordinator first, then update the agent
binary before creating or replacing an enrollment. The first database open with
the updated server invalidates unfinished agent enrollments from older versions.
Restart those requests with the intended email. Already enrolled agents can
reconnect using their saved identity.

Identities are owner-only files under `~/.local/state/tentaicle` on Linux, or
`~/Library/Application Support/tentaicle` on macOS. New agent identities
use separate directories under `agents/`. Existing identities in the original
default location still work when their name is selected. `--state-dir` overrides
the automatic selection.

An agent identity stores the registry URL, machine name, approver, private
signing key, enrollment information, and cached authentication credentials.
Keep it across program exit and agent restart so the agent can reconnect
using its enrolled key. Terminal history stays in memory while the agent runs.

## Revocation, lifetimes, and limits

```sh
./tentaicle devices
./tentaicle device revoke DEVICE_ID
./tentaicle machine revoke office-pc
./tentaicle logout
```

Administrator removal revokes the user's existing clients and machines:

```sh
runuser -u tentaicle -- /opt/tentaicle/tentaicle-server users remove \
  --state-dir /var/lib/tentaicle/auth/state USER_ID_OR_EMAIL
```

Access tokens last five minutes. Desktop refresh credentials rotate automatically
and expire after 30 days, requiring another Google login. A lost refresh response
has one retry within 60 seconds; reuse outside that grace revokes that device.
Agents authenticate with signed, single-use nonces and have no inactivity expiry.

The coordinator rechecks ownership and enabled status for registry operations.
Every terminal connection has an Ed25519-signed grant bound to its user, device,
agent, connection ID, action, and the client's actual DTLS certificate fingerprint.
The grant must be presented before terminal-start frames. Signed leases renew
every 30 seconds and expire after at most 90 seconds without renewal. Expiry or
client revocation detaches the client while the agent keeps its shell running.
Machine revocation stops that agent's registry access.

There are at most 64 active clients and 128 enrolled machines per user, 512 pending
approval transactions, and 128 simultaneous signaling sockets. Public bootstrap
endpoints and browser approval are rate-limited; codes expire after ten minutes.
The coordinator stores token hashes, not plaintext refresh or access credentials.
Back up the private SQLite database consistently, together with its separate
signing key and OAuth configuration; never place them in the source repository.

## Operations

`/healthz` reports liveness and `/readyz` checks the SQLite connection.
The coordinator retains access-event metadata for 30 days. Backups run daily
in UTC under the state directory's `backups/` folder. The latest seven daily
copies are retained. Run `tentaicle-server backup --state-dir <directory>`
as the coordinator's OS user to take today's backup on demand.

For signing-key rotation, generate a fresh key and set `next_signing_key_file`
to its private file. Reload the registry with SIGHUP. Promote it by swapping
`signing_key_file` and `next_signing_key_file` and reloading again. Leave the
previous key in the next slot until existing connections using it have ended.
Then remove the next slot and reload. New grants use the current key. Active
leases continue using the key assigned when their connection began.

For coturn shared-secret authentication, set `turn_mode` to `shared-secret`
and `turn_shared_secret_file` to a private file containing the TURN secret.
List the `turn:` and `stun:` URLs in `ice_servers` and omit static username
and password fields. The coordinator issues TURN credentials for 24 hours by
default. Override this with `turn_credential_ttl_seconds`. To use static
credentials, set `turn_mode` to `static` and supply the username and
credential with the TURN URLs. Verify relay from a different network with
`tentaicle doctor --relay-only <machine>`.

See the [AWS deployment guide](aws.md) for Secrets Manager and volume snapshots.
Live Google login, the deployment's TURN service, and macOS runtime behavior
require validation on the target setup.
