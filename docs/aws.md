# Deploy the coordinator on AWS

The Terraform configuration uses a public IPv4 subnet, an existing Route 53
public hosted zone, and an existing ECR repository. It provisions one Ubuntu
amd64 instance, an Elastic IP, Caddy, an encrypted EBS data volume, and seven
daily volume snapshots. Administration uses Systems Manager Session Manager.
The coordinator listens on loopback, and Caddy provides public HTTPS and
WebSocket forwarding. [Caddy reverse proxy documentation](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy)

## Initial deployment

1. Create the Google Web application OAuth client with the exact redirect URI
   `https://<hostname>/v1/auth/google/callback`. Follow the
   [Google OAuth setup](google-auth.md#google-project-and-public-https).
2. Save the downloaded Google client JSON and a grant-signing seed generated
   by `tentaicle-server keygen --out <private-file>` in separate Secrets
   Manager secrets as text. Supply their ARNs to Terraform. If using coturn
   shared-secret credentials, also store that secret and supply its ARN and
   the relevant ICE URLs. With customer-managed KMS keys, provide the key ARNs
   through `secrets_kms_key_arns` and grant the instance role access in the
   key policy.
3. Publish the coordinator image to ECR. The tagged release workflow can do
   this when the repository variables `TENTAICLE_ECR_ROLE_ARN` and
   `TENTAICLE_ECR_REPOSITORY` are set. The publishing role needs a GitHub OIDC
   trust policy scoped to release tags and ECR push permissions. The workflow
   writes the image digest to its summary.
4. In `deploy/aws`, set the region, public subnet ID, hosted zone ID,
   hostname, ECR repository ARN, image URL including its digest, and secret
   ARNs. Run `terraform init`, review `terraform plan`, then apply it. Keep
   Terraform state private. Wait for cloud-init and check the instance's
   `tentaicle-registry` service through Systems Manager.
   [Systems Manager on Ubuntu](https://docs.aws.amazon.com/systems-manager/latest/userguide/agent-install-ubuntu-64-snap.html)
5. Add the first allowed Google account from the instance.

   ```sh
   sudo docker exec tentaicle-registry /tentaicle-server users add \
     --state-dir /state alice@example.com
   ```

6. Check `https://<hostname>/readyz`. Sign in, enroll an agent, then test
   `tentaicle doctor <machine>` and `tentaicle doctor --relay-only <machine>`
   from a different network. The second test requires a configured TURN server.

## Upgrades and rotation

Update the Terraform image digest and review the replacement plan. The EBS
volume and Elastic IP are separate resources and can attach to the replacement
host. The registry will be briefly unavailable during replacement. Client and
agent identities live on the EBS volume.

For live key rotation, add the next secret ARN to `/etc/tentaicle/runtime.json`
and set `next_signing_key_file` to `/run/tentaicle/next.key` in
`/etc/tentaicle/service.json`. Make sure the instance role can read the new
secret. Run `sudo systemctl reload tentaicle-registry`. Swap the two signing
secret ARNs in the runtime file to promote the next key, then reload. Keep the
previous signing key available until sessions using it have ended. Record
the final references in Terraform inputs so replacements use the same keys.

## Restore

Terraform protects the state volume from accidental destruction. To recover
the coordinator from an EBS snapshot, use a replacement volume from the chosen
snapshot in the target availability zone. A fresh Terraform deployment can
use `restore_snapshot_id` to create that volume. For an existing deployment,
review the state and replacement plan before changing the protected volume.
[Amazon Data Lifecycle Manager settings](https://registry.terraform.io/providers/hashicorp/aws/latest/docs/resources/dlm_lifecycle_policy)

For a SQLite-only restore on a prepared host, stage a daily copy from
`/var/lib/tentaicle/state/backups` outside the state folder. Stop the
coordinator and move the existing `registry.sqlite` and any `-wal` and
`-shm` sidecars aside together. Install the backup as `registry.sqlite`
owned by UID and GID 10001 with mode 0600, then start the coordinator. Verify
readiness, the allow-list, and an existing agent and device. Keep the working
state and the backup until verification succeeds.
