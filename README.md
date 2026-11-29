# Tentaicle

A remote-terminal application in development. See [PLAN.md](PLAN.md) for the architecture and intended product behavior.

`tentaicle` now runs an explicitly selected remote program, such as `/bin/bash -l`, inside a PTY through the test registry. Press **Ctrl-B then d** to detach while keeping the shell and its jobs running; rerun `tentaicle connect` to reattach. Each foreground agent hosts one program with one attached client at a time. See [Run a selected remote program](docs/terminal-test.md) for commands and limits. Build from source with Go 1.26 or newer, or use the updated archives.

`tentaicle-probe` is an interactive WebRTC data-channel experiment. It sends lines between two processes using either loopback signaling or an authenticated test registry. It does not start a shell or implement persistent terminal sessions or reconnection. The test registry uses scoped bearer credentials; the planned Google login and enrollment system is not implemented yet.

The [Google sign-in and enrollment plan](PLAN.md#first-use-and-migration-from-test-credentials) replaces manual token and CA-file distribution with browser approval. It will let you name a remote on first startup, approve it from another device, and access your enrolled machines after signing in locally. Remote private keys stay on the machines that generate them. This is planned functionality; the current prototype still needs the scoped test-token files.

## Registry and two-machine test

For the complete EC2 procedure, including Systems Manager administration, binary upload, TLS, startup, and file distribution, see [Test registry on EC2](docs/ec2-registry-test.md).

For a new STUN/TURN server on that same instance, see [Coturn on EC2](docs/ec2-coturn-test.md).

Build all three executables:

```sh
go build -o bin/ ./cmd/...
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

This probe is a single-connection, message-only test mode; use `tentaicle` for the [interactive terminal test](docs/terminal-test.md). Registration lasts while the agent WebSocket is connected. `/quit`, peer exit, or loss of the registry ends the message test; rerun the agent to accept another client. Configuration persists on disk, but live registrations and in-flight signaling are in memory. Restart the coordinator after changing credentials or ICE configuration; removing a credential and restarting revokes it. Google login, agent public keys, signed grants, leases, SQLite persistence, multiple terminal sessions, and automatic client recovery remain in the implementation plan.

For a private test without opening a public coordinator port, use an existing private network or SSH forwarding for the HTTPS registry connection. STUN/TURN still needs to be reachable by both peers, and the TLS hostname must match the forwarded registry address.

## Local transport experiment

Install Go and [coturn](https://github.com/coturn/coturn). On Arch Linux:

```sh
sudo pacman -S --needed go coturn
go build -o bin/tentaicle-probe ./cmd/tentaicle-probe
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
go build ./...
go test ./...
go test -race ./...
go vet ./...
```

Ordinary tests exercise local SDP exchange, bidirectional binary data delivery, TLS and token checks, machine ownership, role restrictions, routing, replayed answers, duplicate registration, busy machines, negotiation expiry, and disconnect cleanup without production credentials or external services. Actual STUN/TURN compatibility is checked with the interactive experiment.
