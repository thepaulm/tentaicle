# Tentaicle

A remote-terminal application in development. See [PLAN.md](PLAN.md) for the architecture and intended product behavior.

See [TODO.md](TODO.md) for the current checkpoint and deployment steps to resume.

`tentaicle` runs an explicitly selected remote program, such as `/bin/bash -l`, inside a PTY. Press **Ctrl-B then d** to detach while keeping the shell and its jobs running; rerun `tentaicle connect` to reattach. Each foreground agent hosts one program with one attached client at a time. Build from source with Go 1.26 or newer, or use the updated archives.

Use [Google sign-in and remote enrollment](docs/google-auth.md) to deploy the Google-authenticated coordinator, allow your Google account, sign in locally, and name a remote on first startup. Browser approval works from another device; credentials are stored automatically and remote private keys stay on the machines that generate them. The registry enforces its own allow-list independently of Google's Testing status. Live Google sign-in needs deployment verification; automated tests use a local identity provider.

Use the [Herdr integration](docs/herdr.md) to pick an enrolled remote and open its terminal in a local Herdr tab or split.

`tentaicle-probe` remains an interactive message-only WebRTC experiment. The scoped-token registry and [terminal test](docs/terminal-test.md) remain available as an explicitly separate test mode. These test tokens do not work with the Google-authenticated coordinator.

## Registry and two-machine test

For the complete EC2 procedure, including Systems Manager administration, binary upload, TLS, startup, and file distribution, see [Test registry on EC2](docs/ec2-registry-test.md).

For a new STUN/TURN server on that same instance, see [Coturn on EC2](docs/ec2-coturn-test.md).

Build all three executables with Go 1.26 or newer:

```sh
./scripts/build.sh
```

The script writes to `bin/` and disables cgo. Linux binaries are statically
linked and work across glibc versions. To build for a Linux x86-64 remote
from another platform, run:

```sh
GOOS=linux GOARCH=amd64 ./scripts/build.sh bin/linux-amd64
```

The coordinator is a separate HTTPS service: STUN discovers network addresses, while the coordinator authenticates test peers, lists machines, and forwards WebRTC offers and answers. Both peers make outbound connections to the coordinator. The commands below test typed messages with `tentaicle-probe`; use `tentaicle` for the terminal workflow linked above.

Choose a coordinator address reachable from both machines and a STUN/TURN server reachable from both. The coordinator can run on either test machine or a third host. A loopback ICE server is useful only when both peers run on the same host; for an internet test use the existing AWS server's reachable hostname and transport.

On the coordinator, initialize a new private directory outside the repository. Replace `registry.example.com` and `stun.example.com` with the actual endpoints:

```sh
./bin/tentaicle-server probe-init \
  --dir /tmp/tentaicle-registry \
  --machine remote-test \
  --hosts registry.example.com,localhost,127.0.0.1 \
  --ice-server stun:stun.example.com:3478

./bin/tentaicle-server probe \
  --config /tmp/tentaicle-registry/registry.json \
  --listen 0.0.0.0:43817 \
  --tls-cert /tmp/tentaicle-registry/server.crt \
  --tls-key /tmp/tentaicle-registry/server.key
```

Use a reachable IP in `--hosts` instead of a DNS name if needed. Allow inbound TCP 43817 on the coordinator host. The generated CA and server certificate expire after seven days. Clients always verify TLS and the coordinator hostname; there is no certificate-verification bypass. Only `/healthz` is unauthenticated.

Securely copy `agent.token`, `ca.crt`, and the appropriate `tentaicle-probe` binary to the remote machine. Keep `client.token` on your local machine and keep `registry.json` and `server.key` on the coordinator. Token files require owner-only permissions (`chmod 600`). Do not paste their contents into chat or put them in URLs, command arguments, or the repository.

Run in a terminal on the remote machine:

```sh
./tentaicle-probe \
  --registry https://registry.example.com:43817 \
  --registry-ca ./ca.crt \
  --token-file ./agent.token \
  --register remote-test
```

It registers immediately and waits for a client. On your local machine, list machines:

```sh
./bin/tentaicle-probe \
  --registry https://registry.example.com:43817 \
  --registry-ca ./ca.crt \
  --token-file ./client.token \
  --machines
```

Replace `--machines` with `--machine remote-test` to connect. Add `--json` to list machines as JSON. Type a line in either terminal to send it to the other. A registered agent's credential can only announce its assigned machine and answer offers; it cannot enumerate or initiate connections to other machines. Clients can only list and connect to their configured user's machines. A duplicate registration or second connection to a busy machine is rejected.

The registry supplies ICE settings to both peers. To configure a TURN server instead of STUN, set `TENTAICLE_PROBE_TURN_USER` and `TENTAICLE_PROBE_TURN_PASSWORD` in the coordinator's environment before `probe-init`, and pass a `turn:host:3478?transport=udp` URL to `--ice-server`. The private `registry.json` then contains those TURN credentials. Add `--relay-only` to both peers to prove relaying; both must report `selected path: relayed`. STUN alone cannot provide a relay when direct traversal fails.

This probe is a single-connection, message-only test mode; use `tentaicle` for the [interactive terminal test](docs/terminal-test.md). Registration lasts while the agent WebSocket is connected. `/quit`, peer exit, or loss of the registry ends the message test; rerun the agent to accept another client. Configuration persists on disk, but live registrations and in-flight signaling are in memory. Restart the coordinator after changing credentials or ICE configuration; removing a credential and restarting revokes it. Google login, agent public keys, signed grants, leases, and SQLite identities are available through the separate [Google-authenticated coordinator](docs/google-auth.md). Multiple terminal sessions and automatic client recovery remain planned.

For a private test without opening a public coordinator port, use an existing private network or SSH forwarding for the HTTPS registry connection. STUN/TURN still needs to be reachable by both peers, and the TLS hostname must match the forwarded registry address.

## Local transport experiment

Install Go and [coturn](https://github.com/coturn/coturn). On Arch Linux:

```sh
sudo pacman -S --needed go coturn
./scripts/build.sh
```

Start a local STUN server in a separate terminal. The command ignores system configuration, binds to loopback, disables TURN allocation, and writes its log to the terminal:

```sh
turnserver -n --stun-only --listening-ip=127.0.0.1 --listening-port=3478 \
  --no-tls --no-cli --no-tcp --relay-threads=1 \
  --pidfile=/tmp/tentaicle-stun.pid --log-file=stdout
```

Check that STUN answers binding requests:

```sh
turnutils_stunclient -p 3478 127.0.0.1
```

In terminal A:

```sh
./bin/tentaicle-probe --listen 127.0.0.1:8080
```

Within 30 seconds, in terminal B:

```sh
./bin/tentaicle-probe --connect http://127.0.0.1:8080
```

Each terminal reports its connection state and selected ICE candidate types. Type a line in either terminal to send it to the other. `/quit` or Ctrl-C stops that peer. Restart both peers for another experiment.

Signaling and ICE candidates are restricted to loopback for this unauthenticated experiment. Messages are limited to 16 KiB, with a 64 KiB send-buffer threshold; lines are skipped with a warning if the buffer is full. Received messages are quoted rather than interpreted as terminal controls. This prototype's skip behavior is not the planned terminal transport's input-delivery guarantee.

Both peers on one machine will normally select a direct host-to-host path. A successful local connection does not prove internet NAT traversal or TURN relay connectivity; check STUN separately as shown above.

### Optional local TURN test

The probe also accepts `--ice-server turn:127.0.0.1:3478?transport=udp --relay-only`. Both peers read credentials from `TENTAICLE_PROBE_TURN_USER` and `TENTAICLE_PROBE_TURN_PASSWORD`; credentials are not passed as command arguments or printed.

For a local TURN test, replace the STUN-only server with a coturn instance configured with temporary long-term credentials, a realm, `relay-ip=127.0.0.1`, `allow-loopback-peers`, and `no-cli`. Keep its listener on `127.0.0.1`, restrict its relay port range, and store its temporary configuration with mode 0600 outside the repository. Loopback relay permission is for this local experiment only. Both peers must report `selected path: relayed`.

## Verification

```sh
./scripts/build.sh
go test ./...
go test -race ./...
go vet ./...
```

Ordinary tests exercise local SDP exchange, bidirectional binary data delivery, TLS and token checks, machine ownership, role restrictions, routing, replayed answers, duplicate registration, busy machines, negotiation expiry, and disconnect cleanup without production credentials or external services. Actual STUN/TURN compatibility is checked with the interactive experiment.
