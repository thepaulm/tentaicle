# Test registry on EC2

This deploys the scoped-token test registry for a two-machine experiment, using a private test CA. For the separate Google-authenticated coordinator with SQLite identities and browser enrollment, see [Google sign-in and remote enrollment](google-auth.md). To launch a chosen remote program in test mode, see [the terminal test](terminal-test.md). Update the coordinator and both peers from the latest archive for that feature; keep existing token and TLS files.

The commands below use an Ubuntu x86_64 instance in `us-west-2`, with the existing STUN/TURN server running separately. Use the `linux-arm64` archive instead for an arm64 instance. Go, Docker, and coturn are not needed on the registry host.

To install a new coturn server on the same instance, follow [Coturn beside the test registry on EC2](ec2-coturn-test.md). That test uses UDP 43818 and a bounded UDP relay range; use its TURN URL instead of the existing-server port 3478 examples below.

## 1. Prepare the EC2 instance

Launch or reuse an Ubuntu LTS EC2 instance with encrypted EBS storage, a public IPv4 address, and a route through an internet gateway. Associate an Elastic IP if its address should remain stable across stop/start. Optionally point a DNS name at that address. [AWS: Elastic IP addresses](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/elastic-ip-addresses-eip.html).

Use a security group with inbound **TCP 43817** allowed from the public source IPs of your local and remote test machines. Include both networks; a private LAN address is not their internet source address. Keep outbound connectivity available for Systems Manager. If a host firewall is enabled, allow TCP 43817 there too. [AWS: security groups](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-security-groups.html).

| Service | Inbound access on its host |
|---|---|
| Registry | TCP 43817 from both test networks |
| Administration | Systems Manager; no public SSH rule required |
| Existing STUN/TURN server | Its configured listening ports and TURN relay port range; these belong on the TURN host, not this separate registry host |

Both peers need outbound access to the registry and to the existing STUN/TURN server. STUN alone cannot relay a connection when direct traversal fails. Do not reuse the loopback ICE settings from the local experiment.

Enable Systems Manager access for the instance and your AWS identity. If your account does not already manage EC2 through Systems Manager, attach an instance role with `AmazonSSMManagedInstanceCore` and ensure SSM Agent is installed and running; see [AWS instance permissions](https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-getting-started-instance-profile.html). For the SSH/SCP examples below, the instance also needs a running SSH daemon and the public key corresponding to your local EC2 key pair. Install/configure the AWS CLI and Session Manager plugin locally, and follow the [AWS SSH-over-Session-Manager setup](https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-getting-started-enable-ssh-connections.html).

Add an alias to your local SSH configuration, substituting your instance ID and key path:

```sshconfig
Host tentaicle-registry-ec2
    HostName i-REPLACE_WITH_INSTANCE_ID
    User ubuntu
    IdentityFile ~/.ssh/REPLACE_WITH_KEY.pem
    IdentitiesOnly yes
    ProxyCommand aws ssm start-session --region us-west-2 --target %h --document-name AWS-StartSSHSession --parameters portNumber=%p
```

This uses the instance ID for administration. Peers will use its public IP or DNS name for HTTPS. Verify the SSH host key through your trusted administration channel on first connection; keep normal host-key checking enabled.

## 2. Copy the existing binaries

Run locally from this repository. The prepared archives are local build artifacts, not published GitHub releases:

```sh
scp bin/releases/tentaicle-probe-linux-amd64.tar.gz \
  bin/releases/SHA256SUMS tentaicle-registry-ec2:~/
ssh tentaicle-registry-ec2
```

On EC2:

```sh
cd "$HOME"
sha256sum --ignore-missing --check SHA256SUMS
mkdir -p -m 700 "$HOME/tentaicle-registry-test"
tar -xzf tentaicle-probe-linux-amd64.tar.gz -C "$HOME/tentaicle-registry-test"
```

To rebuild archives, compile `./cmd/...` for the target Linux architecture with `CGO_ENABLED=0`; the application binaries use pure-Go cryptography.

## 3. Initialize credentials and TLS

On EC2, as `ubuntu`, set the actual public DNS name or IP of the registry and the existing STUN/TURN hostname. These values are addresses, not secrets:

```sh
REGISTRY_HOST='REPLACE_WITH_REGISTRY_PUBLIC_DNS_OR_IP'
TURN_HOST='REPLACE_WITH_EXISTING_TURN_HOST'
mkdir -p "$HOME/.local/state"
```

For a test that can fall back to TURN, enter a valid username/password pair without putting the password in command history:

```sh
read -r -p 'TURN username: ' TENTAICLE_PROBE_TURN_USER
read -r -s -p 'TURN password: ' TENTAICLE_PROBE_TURN_PASSWORD
printf '\n'
export TENTAICLE_PROBE_TURN_USER TENTAICLE_PROBE_TURN_PASSWORD

"$HOME/tentaicle-registry-test/tentaicle-server" probe-init \
  --dir "$HOME/.local/state/tentaicle-registry-test" \
  --machine remote-test \
  --hosts "$REGISTRY_HOST,127.0.0.1,localhost" \
  --ice-server "turn:$TURN_HOST:3478?transport=udp"

unset TENTAICLE_PROBE_TURN_USER TENTAICLE_PROBE_TURN_PASSWORD
```

Use your TURN server's actual port and transport if different. The current test initializer accepts one ICE URL. With a shared-secret TURN server, use an issued username/password pair, not its administrative shared secret. Allow enough credential lifetime for the experiment; automatic TURN credential renewal is not implemented in the probe.

For a STUN-only attempt, omit the credential entry/export commands and use `--ice-server "stun:$TURN_HOST:3478"` instead. A successful STUN binding response does not guarantee direct traversal between the test networks.

Initialization creates a mode-0700 directory containing:

| File | Where it is needed |
|---|---|
| `registry.json` | EC2 only; token hashes and ICE settings, including TURN credentials |
| `server.key`, `server.crt` | EC2 only |
| `ca.crt` | EC2 and both peers |
| `client.token` | Your local client |
| `agent.token` | The remote machine named `remote-test` |

Files have mode 0600. Initialization refuses to overwrite an existing directory. The CA and server certificates expire after seven days. The host in each peer's `--registry` URL must match a name/IP passed to `--hosts`; there is no TLS verification bypass.

## 4. Start the registry

On EC2, create a transient systemd service so the coordinator continues after the administration session ends. This manages the coordinator, not the remote terminal agent:

```sh
sudo systemd-run \
  --unit=tentaicle-probe-registry \
  --uid=ubuntu --gid=ubuntu \
  --service-type=exec \
  --working-directory=/home/ubuntu/tentaicle-registry-test \
  --property=Restart=on-failure \
  --property=RestartSec=3 \
  --property=UMask=0077 \
  /home/ubuntu/tentaicle-registry-test/tentaicle-server probe \
  --config /home/ubuntu/.local/state/tentaicle-registry-test/registry.json \
  --listen 0.0.0.0:43817 \
  --tls-cert /home/ubuntu/.local/state/tentaicle-registry-test/server.crt \
  --tls-key /home/ubuntu/.local/state/tentaicle-registry-test/server.key
```

A transient service is detached from the invoking terminal. It survives logout but is not installed to start after a reboot; rerun the start command after reboot. See [systemd-run](https://www.freedesktop.org/software/systemd/man/latest/systemd-run.html).

Check its state and verified local HTTPS response:

```sh
sudo systemctl status tentaicle-probe-registry
curl --fail --cacert "$HOME/.local/state/tentaicle-registry-test/ca.crt" \
  https://127.0.0.1:43817/healthz
sudo journalctl -u tentaicle-probe-registry -n 30 --no-pager
```

The health endpoint returns HTTP 200 with an empty body. It is not a browser dashboard. The authenticated WebSocket endpoint is `/v1/probe/signal`.

For a persistent probe backend behind a reverse proxy, the [coordinator
package](google-auth.md#prepare-the-coordinator-on-ubuntu) includes
[`tentaicle-probe.service`](../deploy/systemd/tentaicle-probe.service).
Install the unit and the server binary, and place the existing `registry.json`,
`server.crt`, `server.key`, and `ca.crt` under `/var/lib/tentaicle/probe`.
Make the directory mode 0700 and its files mode 0600, owned by the
`tentaicle` system user. The unit serves TLS at `127.0.0.1:43816`. Configure
the proxy to trust a copy of `ca.crt` and verify a name from the certificate's
subject alternative names. If it includes the loopback IP, check the backend
with `sudo curl --fail --cacert /var/lib/tentaicle/probe/ca.crt https://127.0.0.1:43816/healthz`.

## 5. Distribute each peer's files

Back on your local machine:

```sh
mkdir -p -m 700 "$HOME/tentaicle-client-test"
scp tentaicle-registry-ec2:.local/state/tentaicle-registry-test/client.token \
  tentaicle-registry-ec2:.local/state/tentaicle-registry-test/ca.crt \
  "$HOME/tentaicle-client-test/"
chmod 600 "$HOME/tentaicle-client-test/client.token"

mkdir -p -m 700 "$HOME/tentaicle-remote-test"
scp tentaicle-registry-ec2:.local/state/tentaicle-registry-test/agent.token \
  tentaicle-registry-ec2:.local/state/tentaicle-registry-test/ca.crt \
  "$HOME/tentaicle-remote-test/"
chmod 600 "$HOME/tentaicle-remote-test/agent.token"
```

Securely transfer `agent.token`, `ca.crt`, and the appropriate `tentaicle-probe` binary to a private directory on the remote machine, using its existing SSH access or another trusted file-transfer channel. Choose Linux/macOS and amd64/arm64 to match that machine. Set its token file to mode 0600. Do not send `client.token`, `registry.json`, or `server.key` to that machine. Do not publish or paste token contents or the private registry configuration.

From the local machine, confirm public HTTPS reachability:

```sh
REGISTRY_HOST='REPLACE_WITH_REGISTRY_PUBLIC_DNS_OR_IP'
curl --fail --cacert "$HOME/tentaicle-client-test/ca.crt" \
  "https://$REGISTRY_HOST:43817/healthz"
```

## 6. Register, discover, and connect

On the remote machine, in the directory holding its binary, token, and CA:

```sh
REGISTRY_HOST='REPLACE_WITH_REGISTRY_PUBLIC_DNS_OR_IP'
./tentaicle-probe \
  --registry "https://$REGISTRY_HOST:43817" \
  --registry-ca ./ca.crt \
  --token-file ./agent.token \
  --register remote-test
```

On the local machine, from this repository:

```sh
./bin/tentaicle-probe \
  --registry "https://$REGISTRY_HOST:43817" \
  --registry-ca "$HOME/tentaicle-client-test/ca.crt" \
  --token-file "$HOME/tentaicle-client-test/client.token" \
  --machines

./bin/tentaicle-probe \
  --registry "https://$REGISTRY_HOST:43817" \
  --registry-ca "$HOME/tentaicle-client-test/ca.crt" \
  --token-file "$HOME/tentaicle-client-test/client.token" \
  --machine remote-test
```

The listing should show `remote-test` as `online`, then `busy` while connected. Type into either peer terminal to test both directions. Each peer reports `selected path: direct` or `selected path: relayed`.

To prove TURN rather than merely making it available, add `--relay-only` to both peer commands. Both must report `local=relay remote=relay`. Peer machines need only the registry URL, CA, and scoped token; ICE settings come from EC2.

## Troubleshooting and stopping

| Symptom | Check |
|---|---|
| Public health check times out | Public IP/DNS, internet-gateway route, security group, host firewall, and service status |
| TLS verification fails | Correct `ca.crt`, matching public hostname/IP in the certificate, seven-day expiry, and system clocks |
| HTTP 401 | Correct token file from this initialization; use `client.token` locally and `agent.token` remotely |
| `machine_unavailable` | Agent registration, machine name, and matching credential set |
| `machine_busy` or duplicate registration | Previous peer process is still connected; quit it before retrying |
| Registry works but ICE fails | STUN/TURN hostname reachable from both peers, credential validity, UDP/transport access, and TURN relay port range on the TURN server |

`/quit` ends a peer. Rerun the remote registration command before another connection attempt; this prototype accepts one test connection per process.

Stop the coordinator on EC2 with:

```sh
sudo systemctl stop tentaicle-probe-registry
```

Restarting it preserves the generated config and token identities but disconnects peers and clears live registrations. Removing a credential from the private config and restarting revokes that test credential. Replacing the entire generated state requires distributing new tokens and CA files. When finished with a dedicated test instance, remove its test access rules and stop/terminate resources you no longer need; an Elastic IP remains allocated until explicitly released.
