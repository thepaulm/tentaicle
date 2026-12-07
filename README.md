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
   tentaicle agent run --name office-pc --program /bin/bash -- -l
   ```

   Follow any browser approval prompt for the first enrollment. Leave the
   agent running. Later starts with the same name reuse that enrollment.

   To open directly into Codex or Claude, use `--agent codex` or
   `--agent claude` in place of the `--program` option and its arguments.
   The shorthand uses interactive Bash, so aliases in the remote account's
   `~/.bashrc` work.

3. Back on your local computer, list your remotes and connect.

   ```sh
   tentaicle machines
   tentaicle connect office-pc
   ```

Press **Ctrl-B**, release both keys, then press **d** to detach. Run the same
`connect` command to resume the program. Each named agent supports one running
program with one attached client at a time. Stopping the agent ends the program.

## Administration and integrations

- [Manage access](docs/google-auth.md#invite-users-as-a-registry-administrator)
  to let other Google accounts enroll remotes in their own namespaces.
- [Connect from Herdr](docs/herdr.md) to open an enrolled remote in a local tab or split.
- [Architecture and roadmap](PLAN.md)

## Development checks

```sh
go test ./...
go test -race ./...
go vet ./...
```

The automated tests use a local identity provider and run without production
Google credentials.
