# codimetry-agent

A small Go daemon that connects a Linux server to [Codimetry](https://github.com/codizium/codimetry). It:

- enrolls the server with a one-time `cme_` token and stores its own `cma_` credential (mode 0600);
- sends a heartbeat every 30 seconds;
- keeps the Grafana Alloy configuration in sync with what Codimetry renders, and reloads Alloy;
- rotates its credential when Codimetry asks.

It never collects metrics itself (node_exporter and Alloy do that) and never runs commands sent by the server. All traffic is outbound HTTPS.

## Install

Servers are not installed from this repo. In Codimetry, open **Servers → Add server**, then run the command it shows:

```sh
curl -fsSL https://codimetry.example.com/install.sh | sudo bash -s -- --token cme_…
```

The installer is served by Codimetry, which bakes in its own URL. It downloads this agent's binary for the server's architecture, verifies the checksum, installs node_exporter and Alloy, and starts everything under systemd.

## Build

```sh
go vet ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=0.1.0" -o dist/codimetry-agent-linux-amd64 .
```

Pushing a `v*` tag builds amd64 and arm64 binaries with `.sha256` files and attaches them to a GitHub release. During development, Codimetry's `make agent` builds from a checkout of this repo next to it (`../codimetry-agent`) into its `storage/app/agent-dist`.

## Protocol

The enrollment, heartbeat, config and rotation endpoints are specified in Codimetry's blueprint, `docs/blueprint/05-agent-enrollment.md` and `04-api-contracts.md`.
