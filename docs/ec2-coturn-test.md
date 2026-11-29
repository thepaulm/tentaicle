# Coturn beside the test registry on EC2

Use [coturn](https://github.com/coturn/coturn), the open-source STUN/TURN server used in the local experiment. This procedure assumes an Ubuntu EC2 instance and installs it on the same host as the registry. It configures authenticated TURN over UDP for the first internet test. The WebRTC channel is still encrypted between the peers.

The registry stays on TCP **43817**. We use UDP **43818** for coturn and UDP **50000–50100** for its relay allocations. The test registry currently takes a static TURN username/password pair; shared-secret credential issuance remains part of the production plan.

## STUN-only first test

For the initial direct-connection test, use this section instead of the TURN credential and relay setup below. Keep TCP 43817 for the registry and allow UDP 43818 from both peers' public source IPs. Leave the relay range closed. Coturn's [`stun-only` mode](https://github.com/coturn/coturn/blob/master/README.turnserver) ignores TURN requests.

1. On EC2, find the instance's **private IPv4 address** in the AWS console under its Networking details. Assuming coturn is installed on Ubuntu, put the actual address into this shell variable:

   ```sh
   STUN_PRIVATE_IP='REPLACE_WITH_EC2_PRIVATE_IPV4'
   ```

2. Stop coturn and preserve the current configuration in a root-only backup:

   ```sh
   sudo systemctl stop coturn
   if ! sudo test -e /etc/turnserver.conf.before-stun-test; then
     sudo install -o root -g root -m 600 \
       /etc/turnserver.conf /etc/turnserver.conf.before-stun-test
   fi
   ```

3. Replace the configuration with this STUN-only listener:

   ```sh
   sudo tee /etc/turnserver.conf >/dev/null <<EOF
   listening-port=43818
   listening-ip=$STUN_PRIVATE_IP
   stun-only
   no-tcp
   no-tls
   no-cli
   log-file=stdout
   EOF
   ```

   No TURN username/password or public/private relay mapping is needed for a STUN binding response. Bind to the instance's private interface address; peers contact its public IP through EC2's address mapping.

4. Set permissions and start coturn using the new configuration:

   ```sh
   sudo chown root:turnserver /etc/turnserver.conf
   sudo chmod 640 /etc/turnserver.conf
   sudo systemctl enable coturn
   sudo systemctl restart coturn
   sudo systemctl status coturn --no-pager
   ```

5. Verify the listener and a STUN response on EC2:

   ```sh
   sudo ss -lunp | grep ':43818'
   turnutils_stunclient -p 43818 "$STUN_PRIVATE_IP"
   ```

   Expect a UDP listener and a reported reflexive address. This checks the local service; repeat the STUN client check from a peer network against the EC2 **public IP** to check internet reachability. If the service fails, inspect `sudo journalctl -u coturn -n 50 --no-pager`.

6. Use `stun:EC2_PUBLIC_IP:43818` in the registry's `ice_servers` configuration or its initial `probe-init --ice-server` argument. Use a `stun:` URL, with no TURN credentials, and omit `--relay-only` from both peers. Restart an already running registry after changing its ICE configuration, and start fresh peer processes.

The remaining sections configure authenticated TURN relaying for a later test.

## 1. Add the TURN security-group rules

Keep the existing TCP 43817 rule. Add:

| Protocol | Ports | Source for this test |
|---|---|---|
| UDP | 43818 | Both peers' public source IPs/networks |
| UDP | 50000–50100 | Both peers' public source IPs/networks and the TURN server's own public IP |

Including the server's own public IP supports two peers selecting relay addresses on the same TURN server. If you restrict all traffic within the VPC as well, permit the corresponding self-traffic between the server's relay sockets. For a general public TURN service, relay ports normally accept traffic from arbitrary peer IPs, with TURN allocation authentication and peer permissions controlling relay use. This small test can restrict sources to the known participants.

Apply equivalent rules to an enabled host firewall, and allow outbound UDP for the test. If you use a custom stateless network ACL, it also needs the return traffic allowed. These ports are configured in coturn below; opening only TCP 43817 cannot carry TURN allocations or relayed UDP traffic. [AWS security groups](https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/ec2-security-groups.html).

## 2. Install coturn

On EC2:

```sh
sudo apt-get update
sudo apt-get install -y coturn openssl
sudo systemctl stop coturn
```

Run the remaining setup in one Bash session as the account that owns the registry state (`ubuntu` in the registry guide). The generated password stays in that shell's environment until registry initialization is complete; it is never printed or passed as a command argument.

## 3. Generate credentials and write coturn's config

Replace the public and private IPv4 values using the EC2 console. The public address should preferably be the instance's Elastic IP. EC2's public IPv4 is mapped to its private interface; bind to the private address, and advertise the public/private mapping. Coturn documents this explicitly for EC2 in its [configuration example](https://github.com/coturn/coturn/blob/master/examples/etc/turnserver.conf).

```sh
export TURN_PUBLIC_IP='REPLACE_WITH_EC2_PUBLIC_IPV4'
export TURN_PRIVATE_IP='REPLACE_WITH_EC2_PRIVATE_IPV4'
export TENTAICLE_PROBE_TURN_USER='tentaicle-test'
export TENTAICLE_PROBE_TURN_PASSWORD="$(openssl rand -hex 32)"

if ! sudo test -e /etc/turnserver.conf.before-tentaicle-test; then
  sudo install -o root -g root -m 600 \
    /etc/turnserver.conf /etc/turnserver.conf.before-tentaicle-test
fi
sudo chown root:turnserver /etc/turnserver.conf
sudo chmod 640 /etc/turnserver.conf

sudo tee /etc/turnserver.conf >/dev/null <<EOF
listening-port=43818
listening-ip=$TURN_PRIVATE_IP
relay-ip=$TURN_PRIVATE_IP
external-ip=$TURN_PUBLIC_IP/$TURN_PRIVATE_IP
min-port=50000
max-port=50100
realm=tentaicle-test
lt-cred-mech
user=$TENTAICLE_PROBE_TURN_USER:$TENTAICLE_PROBE_TURN_PASSWORD
fingerprint
no-tcp
no-tcp-relay
no-tls
no-cli
no-multicast-peers
user-quota=8
total-quota=16
log-file=stdout
EOF

sudo systemctl enable --now coturn
sudo systemctl status coturn --no-pager
sudo ss -lunp | grep ':43818'
```

Do not copy `allow-loopback-peers` from the local-only experiment. The configuration requires TURN credentials and deliberately enables only the UDP transport used by the probe. It does not configure TURN over TLS/TCP. Older coturn packages may warn about missing TLS/DTLS certificates when those listeners cannot start; the required listener for this procedure is UDP 43818. A newer coturn may warn that `no-cli` is deprecated; its management CLI stays disabled.

If your distribution's package requires `TURNSERVER_ENABLED=1` in `/etc/default/coturn`, enable that setting before starting its service. If startup fails, inspect `sudo journalctl -u coturn -n 50 --no-pager`. Keep credentials and the contents of `/etc/turnserver.conf` out of shared logs and chat.

## 4. Give the registry the same TURN credentials

Continue in the same EC2 shell so the generated credential variables are still available. Set the public IP or DNS name that both peers will use for the registry; it may be the same public IP as coturn:

```sh
REGISTRY_HOST="$TURN_PUBLIC_IP"
mkdir -p "$HOME/.local/state"
```

For a registry that has **not yet been initialized**, run:

```sh
"$HOME/tentaicle-registry-test/tentaicle-server" probe-init \
  --dir "$HOME/.local/state/tentaicle-registry-test" \
  --machine remote-test \
  --hosts "$REGISTRY_HOST,127.0.0.1,localhost" \
  --ice-server "turn:$TURN_PUBLIC_IP:43818?transport=udp"
```

Then follow [the registry guide's startup and file-distribution steps](ec2-registry-test.md#4-start-the-registry). The initializer places these TURN credentials in the owner-only registry config and distributes ICE settings to authenticated peers. Peer commands do not need a separate TURN password or server address.

For an **already initialized registry**, update only its ICE settings. This preserves its machine credentials and TLS files:

```sh
python3 - <<'PY'
import json
import os
from pathlib import Path
import tempfile

path = Path.home() / '.local/state/tentaicle-registry-test/registry.json'
config = json.loads(path.read_text())
config['ice_servers'] = [{
    'urls': [f"turn:{os.environ['TURN_PUBLIC_IP']}:43818?transport=udp"],
    'username': os.environ['TENTAICLE_PROBE_TURN_USER'],
    'credential': os.environ['TENTAICLE_PROBE_TURN_PASSWORD'],
}]
fd, name = tempfile.mkstemp(prefix='.registry-', dir=path.parent)
try:
    with os.fdopen(fd, 'w') as output:
        json.dump(config, output, indent=2)
        output.write('\n')
    os.replace(name, path)
finally:
    if os.path.exists(name):
        os.unlink(name)
print('Updated private ICE settings; authentication and TLS files preserved')
PY

sudo systemctl restart tentaicle-probe-registry
```

If that registry was initialized but its service was not started yet, use the startup command in the registry guide instead of `systemctl restart`. An existing TLS certificate must already include the public address or hostname used by the peers.

After either initialization or update:

```sh
unset TENTAICLE_PROBE_TURN_USER TENTAICLE_PROBE_TURN_PASSWORD
```

If you leave this shell before configuring the registry, the saved coturn configuration still holds the credential. Recover it through a private local process rather than printing the config into a logged administration session.

## 5. Test from the peer networks

From a machine outside this EC2 instance, a STUN-only check is:

```sh
turnutils_stunclient -p 43818 REPLACE_WITH_EC2_PUBLIC_IPV4
```

That checks the STUN listener; it does not prove authenticated TURN allocation or relay traffic. The actual proof uses both peers:

On the remote machine:

```sh
./tentaicle-probe \
  --registry https://REPLACE_WITH_REGISTRY_HOST:43817 \
  --registry-ca ./ca.crt \
  --token-file ./agent.token \
  --register remote-test \
  --relay-only
```

On the local machine, from this repository:

```sh
./bin/tentaicle-probe \
  --registry https://REPLACE_WITH_REGISTRY_HOST:43817 \
  --registry-ca "$HOME/tentaicle-client-test/ca.crt" \
  --token-file "$HOME/tentaicle-client-test/client.token" \
  --machine remote-test \
  --relay-only
```

Both should report `selected path: relayed (local=relay remote=relay)`. Send a line in each direction. Then rerun the agent and client without `--relay-only` to check whether their networks permit a direct connection.

If registration works but relaying fails, check UDP listener access, coturn's service log, the public/private mapping, the matching relay range in both coturn and AWS, outbound UDP, and matching credentials in the two private configs. If both peers use this TURN server, include its own address in relay-range source rules. This procedure has not yet been exercised on the user's EC2 host.
