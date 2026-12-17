# solace-broker-mcp

[![Build Status](https://github.com/SolaceProducts/solace-broker-mcp/workflows/Build%20and%20Test/badge.svg)](https://github.com/SolaceProducts/solace-broker-mcp/actions)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)
[![Go Version](https://img.shields.io/github/go-mod/go-version/SolaceProducts/solace-broker-mcp)](go.mod)
[![Contributor Covenant](https://img.shields.io/badge/Contributor%20Covenant-2.1-4baaaa.svg)](.github/CODE_OF_CONDUCT.md)
[![Latest Release](https://img.shields.io/github/v/release/SolaceProducts/solace-broker-mcp)](https://github.com/SolaceProducts/solace-broker-mcp/releases)

A Model Context Protocol (MCP) server for Solace event brokers, built with Go using the official [MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk).

This server is one of several Solace MCP servers. To see all of them, go to [Solace Platform MCP Servers](https://github.com/SolaceProducts/solace-platform-mcp).

## Table of Contents

- [Overview](#overview)
- [Features](#features)
- [Architecture](#architecture)
- [Tools](#tools)
- [Guides](#guides)
- [Prerequisites](#prerequisites)
- [Quickstart](#quickstart)
  - [Configuration](#configuration)
  - [Binary Deployment](#binary-deployment)
  - [Connect from Claude Code](#connect-from-claude-code)
  - [Connect from Solace Agent Mesh](#connect-from-solace-agent-mesh)
- [Alternative Deployment Methods](#alternative-deployment-methods)
  - [Docker Deployment](#docker-deployment)
  - [Install with go install](#install-with-go-install)
  - [Kubernetes Deployment](#kubernetes-deployment)
- [Development Setup](#development-setup)
  - [Configuration Options](#configuration-options)
- [Project Structure](#project-structure)
- [CI](#ci)
- [Contributing](#contributing)
- [Support](#support)
- [Security](#security)
- [Disclaimer](#disclaimer)
- [License](#license)

## Overview

solace-broker-mcp is an HTTP service that exposes Solace event broker management and monitoring to AI assistants through MCP. The server provides 60 tools: 32 read-only tools that query event broker status, inspect queues, diagnose client issues, and monitor message traffic, plus 28 optional write and action tools (off by default) for operational actions and configuration. It uses the Solace Element Management Protocol (SEMP) v1 and v2 APIs.

MCP-compatible clients, for example, Claude Code, invoke these tools using natural language. The AI assistant translates requests into tool calls. The server handles authentication, rate limiting, retries, and response formatting.

## Features

- **32 read-only monitoring tools** — Event broker status, Message VPNs, queues, topic endpoints, clients, client usernames and profiles, REST Delivery Points, bridges, Kafka Receivers/Senders, and SEMPv2 schema introspection
- **28 optional write and action tools** — Disconnect clients, delete queued messages, reset statistics, and create, update, or delete Message VPNs, queues, queue subscriptions, topic endpoints, REST Delivery Points, and Kafka Receivers and Senders with their bindings; gated behind `enable_write_tools` (off by default)
- **Client authentication** — Development mode (no authentication), static bearer tokens, or OAuth 2.1/OpenID Connect (OIDC) with JSON Web Token (JWT) validation
- **Claim-based tool authorization** — Under OAuth mode, gate individual MCP tools by a configurable OIDC claim carrying the caller's group or role memberships (`groups` by default); `list-brokers` stays exempt so callers can always discover configured event brokers
- **Multi-event-broker configuration** — Connect to multiple event brokers and address them by configured alias
- **Retry and rate limiting** — Configurable backoff intervals and concurrent request limits per event broker
- **Deployment options** — Standalone binary, Docker container, or Go source
- **TLS/HTTPS support** — Optional certificate-based transport encryption
- **Structured logging** — JSON output with automatic credential redaction

## Architecture

The server implements the MCP HTTP transport specification and exposes event broker operations as MCP tools. When an AI assistant invokes a tool, the server executes the corresponding SEMP API request against the target event broker and returns structured data to the client.

**Component diagram:**

```
                                           ┌───────────────────┐
                                           │  OAuth IdP        │
                                           │  (Keycloak etc.)  │ ◀── JWT validation
                                           │                   │     (production only)
                                           └─────────┬─────────┘
                                                     │
                                                     ▼
┌──────────────────┐   MCP over HTTP    ┌──────────────────────────┐   SEMPv1 + SEMPv2    ┌──────────────────┐
│                  │                    │   Broker MCP Server      │                      │                  │
│   AI Agent       │ ────────────────▶ │                          │  ──────────────────▶ │  Solace          │
│  (Claude Code,   │   JSON-RPC         │  • Auth (OAuth / token)  │   HTTP(S) /SEMP      │  Event           │
│  Claude Desktop) │   + Bearer JWT     │  • 32 read + 28 write    │                      │  Brokers         │
│                  │                    │  • Rate-limit + retry    │                      │                  │
│                  │ ◀──────────────── │  • SEMP client pool      │ ◀──────────────────  │                  │
└──────────────────┘                    └──────────────────────────┘  basic/bearer/oauth  └──────────────────┘
```

## Tools

The server exposes read-only tools grouped by what they inspect, plus write tools for operational actions and configuration management. Every tool except `list-brokers` and `describe-semp-schema` takes a `broker` parameter naming a configured event broker alias. See the [Tools Reference](docs/tools-reference.md) for full per-tool parameters, output shape, and example invocations; the [user guide](docs/user-guide.md#tools-reference) has the narrative overview.

> **Note:** Results are interpreted and acted on by an AI assistant. Treat tool output as input to a human decision, not as verified fact, and confirm any write or destructive action before allowing it. See the [Disclaimer](#disclaimer).

| Category | Tools | Description |
|---|---|---|
| Discovery | `list-brokers`, `describe-semp-schema` | List configured event broker aliases for use as the `broker` parameter; look up a SEMPv2 operation's request-body schema before calling a write tool |
| Event broker status | `get-broker-status`, `get-redundancy-status` | Snapshot of version, uptime, resources, spool, and high availability (HA) and mate-link state |
| Replication | `get-replication-status` | Replication role, sync eligibility, bridge status, transaction mode, and queued-message counts |
| Message VPN | `list-vpns`, `get-vpn-status`, `get-message-rates` | List VPNs, check per-VPN service status, read message and byte rates |
| Queues | `list-queues`, `get-queue-metrics`, `list-queue-subscriptions`, `list-queue-consumers` | List queues with cumulative spooled count and throughput; drill into a single queue for authoritative current depth, spool, and rates; list a queue's topic subscriptions; list the consumers bound to a queue with their window and ACK counters |
| Topic endpoints | `list-topic-endpoints`, `get-topic-endpoint` | List topic endpoints with destination topic, spool usage, and bind count; read every attribute of one topic endpoint |
| Clients | `list-clients`, `get-client-details`, `list-client-subscriptions`, `list-slow-subscribers` | List connections, inspect per-client rates and discards, list subscriptions, filter for slow-subscriber-flagged clients |
| REST Delivery Points | `list-rdps`, `get-rdp-status` | List RDPs; inspect bindings, REST consumers, and last failure reason |
| Bridges | `list-bridges`, `get-bridge-status` | List bridges with inbound/outbound connection state; inspect a single bridge's connection establisher and failure category |
| Kafka | `list-kafka-receivers`, `get-kafka-receiver-status`, `list-kafka-senders`, `get-kafka-sender-status` | List Kafka Receivers/Senders with up/down status; inspect a single receiver's or sender's topic/queue-binding status |
| Discards | `get-discard-stats`, `list-queue-discards` | Event-broker-wide and per-VPN discard aggregates; per-queue discard counters |
| Actions | `delete-queue-messages`, `clear-queue-stats`, `disconnect-client`, `clear-client-stats` | One tool per operational action. Destructive tools (`delete-queue-messages`, `disconnect-client`) are annotated `destructiveHint` so clients can prompt before invocation, and their descriptions ask the model to confirm; the `clear-*-stats` tools are non-destructive. |
| Management | `create-message-vpn`, `update-message-vpn`, `delete-message-vpn`, `create-queue`, `update-queue`, `delete-queue`, `create-queue-subscription`, `delete-queue-subscription`, `create-topic-endpoint`, `update-topic-endpoint`, `delete-topic-endpoint`, `create-rdp`, `update-rdp`, `delete-rdp` | Create, update, and delete Config API objects (Message VPNs, queues, queue subscriptions, topic endpoints, REST Delivery Points). `delete-*` and the service-affecting `update-*` tools are annotated `destructiveHint` so clients can prompt before invocation, and their descriptions ask the model to confirm; `create-*` is additive and not annotated (except the two Kafka bridge creates below). |
| Kafka bridges (write) | `create-kafka-receiver`, `update-kafka-receiver`, `delete-kafka-receiver`, `create-kafka-receiver-topic-binding`, `delete-kafka-receiver-topic-binding`, `create-kafka-sender`, `update-kafka-sender`, `delete-kafka-sender`, `create-kafka-sender-queue-binding`, `delete-kafka-sender-queue-binding` | Create, update, and delete Kafka Receivers and Senders and their topic/queue bindings. Passwords, client secrets and other credentials are rejected by the server and must be set out of band; the create result tells the user how. `create-kafka-receiver` and `create-kafka-sender` are annotated `destructiveHint` (unlike other `create-*` tools) because a bridge opens an outbound connection to a host the caller chooses, so they are audited. |

**The action and management tools are write tools, gated behind `enable_write_tools: true` in the configuration (default off; not registered in `tools/list` when disabled).** That's 28 write tools in total (four action, 24 management), on top of the 32 read-only tools.

> **Confirmation is not enforced.** `enable_write_tools` is the only enforced control. `destructiveHint` and the confirmation text in tool descriptions are hints, not enforced by the MCP protocol; whether the user is actually prompted depends on the client and the model.

## Guides

- [User Guide](docs/user-guide.md) — overview, tools reference, deployment, and troubleshooting
- [Tools Reference](docs/tools-reference.md) — per-tool parameters, output schema, and example invocations for all 60 tools
- [Examples](docs/examples.md) — Claude Desktop configuration, natural-language queries, and multi-event-broker setup
- [Configuration](docs/configuration.md) — server settings, event broker configuration, client authentication, rate-limit/retry settings, and outbound HTTP proxy support
- [Authentication](docs/authentication.md) — OAuth/OIDC and static token setup for MCP clients
- [Observability](docs/observability.md) — enable metrics, audit records, traces, correlation IDs, and saturation logs; includes the live metric and audit schema
- [Agent Mesh Integration](docs/sam-integration.md) — wire this MCP server into a Solace Agent Mesh project as an agent

## Prerequisites

- Access to one or more Solace event brokers, version 10.8.1 LTS or later, with SEMP management enabled
- [Docker](https://docs.docker.com/get-docker/) (for Docker deployment) or a supported OS/arch for the binary (linux/amd64, linux/arm64, darwin/amd64, darwin/arm64, windows/amd64). The darwin binaries need macOS 13 or later
- **For Development / Building from Source:**
  - [Go 1.27.5+](https://go.dev/dl/) — required to build and run the MCP server from source
  - Not needed if using pre-built binaries or Docker images

## Quickstart

Configure, run the binary, connect — three steps to a first successful query.
Already know you want Docker, `go install`, or Kubernetes instead of the
binary? Finish [Configuration](#configuration) below, then see
[Alternative Deployment Methods](#alternative-deployment-methods).

### Configuration

Binary, Docker, and `go install` deployments use the same YAML configuration file and `.env` credentials file. Kubernetes carries the equivalent settings in its own ConfigMap and Secret manifests instead — see [Kubernetes Deployment](#kubernetes-deployment).

**1. Create a configuration file** (`broker-config.yaml`):

```yaml
mcp_client_auth:
  mode: disabled        # no client auth — local development only

brokers:
  my-broker:
    url: "http://my-broker.example.com:8080"
    auth:
      mode: basic
      username: "${BROKER_USERNAME}"
      password: "${BROKER_PASSWORD}"
```

`mcp_client_auth.mode: disabled` skips client authentication entirely; use this only for local development. For production, set `mcp_client_auth.mode: oauth` and provide `issuer`, `audience`, and `resource_url`. Optional `scopes_supported` is the PRM scope list this process advertises (omit or empty → `["openid"]`; Entra needs `openid`, `offline_access`, and this API’s delegated scope). This server does not authorize inbound tokens against that list. See [Authentication](docs/authentication.md#step-2-configure-the-mcp-server). A third mode, `static`, accepts a fixed bearer token for local development with a realistic authentication flow. See [Authentication](docs/authentication.md) for full setup instructions.

`disabled` and `static` logs carry no real caller attribution (`static` logs every call as `dev-user`); use `oauth` when audit logs must identify who ran a tool — see [Client Authentication Settings](docs/configuration.md#client-authentication-settings). Other production concerns beyond this Quickstart — claim-based tool authorization and narrowing `tools/list` per caller — are covered in [Tool authorization](docs/configuration.md#tool-authorization) and the [Audit Trail](docs/observability.md#audit-trail--implemented) reference; none of them are required to get a first query working.

Each event broker needs:
- `url` — the SEMP management API base URL
- `auth.mode` — `basic`, `bearer`, or `oauth` (the following examples use basic authentication; for bearer token authentication, set `auth.mode: bearer` and provide `auth.token` instead; for OAuth token exchange, see [Step 2b: Configure Broker OAuth (Hop 2)](docs/authentication.md#step-2b-configure-broker-oauth-hop-2))
- `auth.username` / `auth.password` — credentials (use `${VAR_NAME}` to reference environment variables)

**Event broker alias contract.** The map key under `brokers:` (for example, `my-broker`) is the alias that appears in tool inputs (`broker="my-broker"`), logs, and `list-brokers` output. Aliases must be 1-63 characters, contain only letters, digits, and hyphens, and start and end with an alphanumeric character. Comparison is case-insensitive; `Prod` and `prod` collide and the server refuses to start. Original casing is preserved in all user-facing output.

Add more brokers by adding more entries under `brokers:` — see [Multi-Broker Configuration](docs/examples.md#multi-broker-configuration) for a worked example.

**2. Create a `.env` file** next to the configuration file:

```env
BROKER_USERNAME=admin
BROKER_PASSWORD=admin
```

The `.env` file is loaded automatically. Environment variables set directly (for example, in CI/CD) take precedence over `.env` values. See [Configuration Options](#configuration-options) for all settings, including port, TLS, and file path overrides.

---

This Quickstart continues with the binary — a single executable with no
dependencies, suitable for local development and VM deployment. Already know
you want Docker, `go install`, or Kubernetes instead? Skip ahead to
[Alternative Deployment Methods](#alternative-deployment-methods); each shares
the configuration above. For contributors running from source, see
[Development Setup](#development-setup).

### Binary Deployment

Download the archive for your platform from the [latest release](https://github.com/SolaceProducts/solace-broker-mcp/releases/latest). Available platforms: linux/amd64, linux/arm64, darwin/amd64, darwin/arm64, windows/amd64.

On macOS, download from the command line, not a browser. A browser marks the file as downloaded, and Gatekeeper then blocks the unsigned binary (see [macOS Blocks the Downloaded Binary](docs/user-guide.md#macos-blocks-the-downloaded-binary)). With the [GitHub CLI](https://cli.github.com/), signed in with `gh auth login`, fetch the latest release:

```bash
gh release download --repo SolaceProducts/solace-broker-mcp \
  --pattern 'solace-broker-mcp-*-darwin-arm64.tar.gz' \
  --pattern checksums-sha256.txt
```

Without the GitHub CLI, use `curl`. The first line looks up the latest release tag; to install a specific release, set `VERSION` to its tag instead:

```bash
VERSION=$(curl -sL -o /dev/null -w '%{url_effective}' https://github.com/SolaceProducts/solace-broker-mcp/releases/latest | sed 's#.*/##')
curl -LO "https://github.com/SolaceProducts/solace-broker-mcp/releases/download/${VERSION}/solace-broker-mcp-${VERSION}-darwin-arm64.tar.gz"
curl -LO "https://github.com/SolaceProducts/solace-broker-mcp/releases/download/${VERSION}/checksums-sha256.txt"
```

On an Intel Mac, replace `darwin-arm64` with `darwin-amd64`.

On other platforms, download the archive and `checksums-sha256.txt` from the release page.

Verify the checksum and extract:

```bash
# Verify checksum
shasum -a 256 -c checksums-sha256.txt --ignore-missing

# Extract
tar xzf solace-broker-mcp-v*.tar.gz
```

The `windows/amd64` archive is a `.zip`, not a `.tar.gz`. In PowerShell:

```powershell
Expand-Archive solace-broker-mcp-v*-windows-amd64.zip -DestinationPath solace-broker-mcp
```

To verify the checksum on Windows, compare the hash against the matching line in `checksums-sha256.txt`:

```powershell
Get-FileHash solace-broker-mcp-v*-windows-amd64.zip -Algorithm SHA256
```

The archive contains the binary, a full-reference example configuration file (`broker-config.example.yaml`, every option documented inline — see [Configuration](docs/configuration.md) for the field-by-field reference), and the license. For this Quickstart, use the `broker-config.yaml` you created in [Configuration](#configuration) above.

Run the MCP server with the configuration file:

```bash
CONFIG_FILE=./broker-config.yaml ./solace-broker-mcp
```

On Windows (PowerShell), run the extracted binary:

```powershell
$env:CONFIG_FILE = ".\broker-config.yaml"; .\solace-broker-mcp\solace-broker-mcp.exe
```

If the configuration file is named `broker-config.yaml` in the current directory, the server does not require `CONFIG_FILE`.

Verify:

```bash
curl http://localhost:9090/livez
# {"status":"alive"}
```

In PowerShell, use `curl.exe` (plain `curl` is an alias for `Invoke-WebRequest`):

```powershell
curl.exe http://localhost:9090/livez
```

The binary is statically linked with no external dependencies. It handles `SIGTERM` and `SIGINT` for graceful shutdown.

**Optional: verify supply-chain provenance.** Every release archive also carries a build provenance attestation. Verifying it proves the archive was produced by this repository's `release.yml` workflow, not rebuilt or replaced by someone else. This is a stronger guarantee than the checksum, which only proves the file matches the checksums list published beside it. Verification requires the [GitHub CLI](https://cli.github.com/), authenticated with `gh auth login` (the attestation is fetched from the GitHub API, which needs a token even for a public repository):

```bash
gh attestation verify solace-broker-mcp-v1.2.0-linux-amd64.tar.gz \
  --repo SolaceProducts/solace-broker-mcp \
  --signer-workflow SolaceProducts/solace-broker-mcp/.github/workflows/release.yml
```

Pass the exact archive filename: the command takes a single file, so a glob such as `solace-broker-mcp-v*.tar.gz` fails when you have more than one archive in the directory. `--signer-workflow` is what pins the attestation to the release workflow; `--repo` alone would accept an attestation minted by any workflow in this repository.

Most releases also carry a CycloneDX SBOM (`solace-broker-mcp-<tag>.cdx.json`), covered by the same checksums file above. Generation is best-effort and never blocks a release, so its absence on a given release means generation failed that run, not that this project doesn't publish one — see [RELEASING.md](RELEASING.md#sbom-and-dependency-classification) for how it's produced and verified.

### Connect from Claude Code

After the MCP server is running (via binary, Docker, or `go run`), add it as an MCP server:

```bash
claude mcp add solace-broker --transport http http://localhost:9090/mcp
```

> **If `claude mcp add` can't reach the server,** try `http://127.0.0.1:9090/mcp` instead of `localhost`. On some systems `localhost` resolves to the IPv6 loopback (`::1`) while the server listens on IPv4 only, so the connection fails even though the server is up.

Example query:

```
List queues in <your-vpn-name> on my-broker
```

The VPN name is per-broker — see [Natural-Language Queries](docs/examples.md#natural-language-queries) for how to find yours.

### Connect from Solace Agent Mesh

The Quickstart configuration above (`mcp_client_auth.mode: disabled`) already matches the guide's local no-auth example — no configuration change is needed to try this. For a shared or production deployment, switch to `mcp_client_auth.mode: static` or `oauth` and set the connector's Authentication Type to match; see [Authentication](docs/authentication.md).

In your Agent Mesh project, add an MCP-tooled agent that points at this server. For complete setup instructions, including the connector wizard fields, see [Agent Mesh Integration](docs/sam-integration.md).

Example queries through the Agent Mesh web UI:

```
What event brokers are configured?
List the queues on my-broker's <your-vpn-name> VPN.
```

The VPN name is per-broker — see [Natural-Language Queries](docs/examples.md#natural-language-queries) for how to find yours.

## Alternative Deployment Methods

Docker and `go install` share the [Configuration](#configuration) step from the Quickstart above, with one addition required for Docker (below) before running the container.

### Docker Deployment

**Required:** the Quickstart configuration above (like `broker-config.example.yaml`) uses `mcp_client_auth.mode: disabled`, which binds `127.0.0.1` only — inside a container that is the *container's* loopback, so the published port refuses connections. Bind all interfaces and pair that with a token so the port is not left unauthenticated:

```yaml
listen_address: "0.0.0.0"
mcp_client_auth:
  mode: static
  dev_token: "${DEV_TOKEN}"
```

Set `DEV_TOKEN` in the `--env-file`. See [deploy/kubernetes/](deploy/kubernetes/README.md) for the same combination applied to a cluster.

```bash
docker run -d \
  --name solace-broker-mcp \
  -p 9090:9090 \
  -v /path/to/config.yaml:/etc/mcp-server/config.yaml:ro \
  --env-file /path/to/.env \
  ghcr.io/solaceproducts/solace-broker-mcp:latest
```

> **Note:** If the repository is private, authenticate with the GitHub Container Registry (GHCR) before pulling:
> ```bash
> gh auth token | docker login ghcr.io -u $(gh api user --jq .login) --password-stdin
> ```

> **If you cap the container's memory** — `--memory`, or `mem_limit` in Compose — pass `-e GOMEMLIMIT` at 75% of that cap alongside it. The Go runtime reads the cgroup CPU limit but never the memory one, so an uninformed process runs right up against a cap it cannot see. The command above sets no memory limit and so needs no `GOMEMLIMIT`; the two belong together. Note the suffix is Go's `MiB`, not Docker's `m`, and an unparseable value kills the process at startup. See [Resource requests and limits](docs/observability.md#resource-requests-and-limits) for the rule and what it is measured against.

The container reads configuration from `/etc/mcp-server/config.yaml` by default. Pass the credentials via `--env-file` or individual `-e` flags.

Verify:

```bash
curl http://localhost:9090/livez
# {"status":"alive"}
```

The image includes a built-in Docker health check using the binary's `--health` flag (no shell or curl needed in the container). Check status with `docker inspect --format '{{.State.Health.Status}}' solace-broker-mcp`, and the reason for a failure with `docker inspect --format '{{json .State.Health.Log}}' solace-broker-mcp`.

With TLS configured, the probe verifies the server's certificate against the file at `tls_cert_file`, which must therefore be readable inside the container and must carry at least one DNS or IP Subject Alternative Name (SAN); a certificate identified only by Common Name reports the container unhealthy even though the server serves HTTPS fine. See [Health Check Fails](docs/user-guide.md#troubleshooting) for the diagnostics.

**Optional: verify image provenance.** The image carries a build provenance attestation, published to the registry alongside it. Verifying it proves the image was built by this repository's `release.yml` workflow:

```bash
gh attestation verify oci://ghcr.io/solaceproducts/solace-broker-mcp:latest \
  --repo SolaceProducts/solace-broker-mcp \
  --signer-workflow SolaceProducts/solace-broker-mcp/.github/workflows/release.yml
```

As with the binary attestation command shown earlier, `--signer-workflow` is what pins the attestation to the release workflow rather than to the repository at large. By default the attestation is fetched from the GitHub API; add `--bundle-from-oci` to read the copy stored beside the image on `ghcr.io` instead, which is also the copy `cosign` verifies.

**Docker Compose:**

```yaml
services:
  solace-broker-mcp:
    image: ghcr.io/solaceproducts/solace-broker-mcp:latest
    ports:
      - "9090:9090"
    volumes:
      - ./config.yaml:/etc/mcp-server/config.yaml:ro
    env_file:
      - .env
```

### Install with go install

If you have the Go toolchain installed ([Go 1.27.5+](https://go.dev/dl/)), install the server directly from source:

```bash
go install github.com/SolaceProducts/solace-broker-mcp/cmd/server@latest
```

This builds the latest tagged release and places a `server` binary in `$(go env GOBIN)` (or `$(go env GOPATH)/bin`). Ensure that directory is on your `PATH`. Pin a specific version by replacing `@latest` with a tag, for example, `@v1.2.0`.

Run it the same way as the downloaded binary, pointing `CONFIG_FILE` at your configuration file:

```bash
CONFIG_FILE=./broker-config.yaml server
```

> **Note:** The installed binary is named `server` (the command's package directory), not `solace-broker-mcp`. Rename it or create a symlink if you prefer the longer name. Unlike release archives, `go install` does not include the example configuration file or license — the `broker-config.yaml` from [Configuration](#configuration) above is enough to run; for the full field-by-field reference, copy `broker-config.example.yaml` from the repository.

Verify:

```bash
curl http://localhost:9090/livez
# {"status":"alive"}
```

### Kubernetes Deployment

Reference manifests — ConfigMap, Secret, Deployment, and a ClusterIP Service —
are in [`deploy/kubernetes/`](deploy/kubernetes/):

```bash
kubectl apply -f deploy/kubernetes/
```

Read [`deploy/kubernetes/README.md`](deploy/kubernetes/README.md) first: it
lists the values that must be set before applying (`DEV_TOKEN` ships empty and
the pod will not start without it), the image-tag naming, and how to switch to
production OAuth.

Once the server is running via any of the above, continue with [Connect from Claude Code](#connect-from-claude-code) or [Connect from Solace Agent Mesh](#connect-from-solace-agent-mesh).

## Development Setup

### 1. Clone and Install Dependencies

```bash
git clone https://github.com/SolaceProducts/solace-broker-mcp.git
cd solace-broker-mcp
go mod download
```

### 2. Install the Git Hooks

```bash
make hooks
```

Run this once per clone. This installs `.githooks/prepare-commit-msg` into your repository's hooks directory (normally `.git/hooks/`), read out of `origin/main` rather than out of your working tree, so run `git fetch` first on a fresh clone. It adds the Developer Certificate of Origin (DCO) `Signed-off-by` trailer that the required `DCO` check looks for, so you do not have to remember `git commit -s`. Use `HOOKS_REF=HEAD make hooks` when you are editing the hook itself. See [Sign off automatically](.github/CONTRIBUTING.md#sign-off-automatically), and the header of `.githooks/prepare-commit-msg` for why the hook is copied from a trusted ref rather than activated with `core.hooksPath`.

### 3. Create Event Broker Configuration and Credentials

Create `broker-config.yaml` and `.env` in the repo root (both are gitignored). See [Configuration](#configuration) for the file format and examples.

### 4. Run the MCP Server

```bash
go run ./cmd/server
```

The MCP server listens on port `9090` by default and serves the MCP endpoint at `/mcp`. The canonical liveness endpoint is `/livez`, which returns `{"status":"alive"}`. `/health` is retained for backward compatibility and preserves its original `{"status":"healthy"}` body; it is not a body-identical alias of `/livez`.

### Configuration Options

The server requires a YAML configuration file (event broker definitions) and credentials (via `.env` file or environment variables). Environment variables override file paths and port settings.


**Configuration and credential file locations:**

| Setting | Env var | Default |
|---|---|---|
| Configuration file path | `CONFIG_FILE` | `broker-config.yaml` in current directory |
| Credentials file path | `ENV_FILE` | `.env` next to configuration file |

**Server settings:**

| Setting | Env var | YAML field | Default |
|---|---|---|---|
| Port | `MCP_SERVER_PORT` | `port` | `9090` |
| TLS certificate | — | `tls_cert_file` | none (plain HTTP) |
| TLS private key | — | `tls_key_file` | none (plain HTTP) |

Environment variables take precedence over YAML settings, which take precedence over defaults.

**TLS (HTTPS):**

To enable HTTPS, add both `tls_cert_file` and `tls_key_file` to the YAML configuration:

```yaml
port: 9090
mcp_client_auth:
  mode: disabled
tls_cert_file: "/etc/certs/server.pem"
tls_key_file: "/etc/certs/server-key.pem"

brokers:
  my-broker:
    url: "http://broker:8080"
    auth:
      mode: basic
      username: "${BROKER_USERNAME}"
      password: "${BROKER_PASSWORD}"
```

When both are configured, the server starts with HTTPS. When neither is configured, the server uses plain HTTP. Providing only one is a startup error. The certificate must carry at least one DNS or IP SAN. See [Configuration](docs/configuration.md) for why, and for the container health check consequence.

### 5. Connect from Claude Code

See [Connect from Claude Code](#connect-from-claude-code) in the Quickstart section.

## Project Structure

```
solace-broker-mcp/
├── cmd/server/          # Entry point — starts the MCP server
├── internal/
│   ├── auth/            # OAuth/JWT authentication middleware
│   ├── config/          # YAML config loading, env var substitution, validation
│   ├── composite/       # YAML-driven composite tool engine (loader, executor)
│   ├── defaults/        # Default values with assumption annotations
│   ├── semp/            # SEMP client layer (event broker pool, HTTP client, spec parser)
│   ├── tools/           # MCP tool registration, event broker resolution, tool call logging
│   └── version/         # Build-time version injection
├── docs/                # Architecture and secure logging rules
├── .claude/skills/      # Claude Code skills (see the SKILL.md in each)
├── .github/workflows/   # GitHub Actions CI
├── broker-config.yaml   # Local event broker config (gitignored)
├── .env                 # Local credentials (gitignored)
├── go.mod
├── go.sum
└── README.md
```

## CI

GitHub Actions CI runs automatically on pull requests targeting `main` and on pushes to `main`. The workflow runs lint (golangci-lint), build, `go vet`, unit tests, end-to-end (E2E) tests against real Solace event brokers, and OAuth integration tests.

## Contributing

We welcome contributions! See our [Contributing Guidelines](.github/CONTRIBUTING.md) for details on:

- Reporting bugs and requesting features
- Development setup and workflow
- Coding standards and testing requirements
- Pull request process

Read our [Code of Conduct](.github/CODE_OF_CONDUCT.md) before participating.

## Support

- **Solace support contract:** Contact support@solace.com.
- **Everyone else:** Ask in the [Solace Community](https://solace.community/).

See [SUPPORT.md](.github/SUPPORT.md) for details.

## Security

The server's own broker credentials are never included in tool results or error messages, and passwords stored on the broker are never returned to the AI. Write tools (off by default) reject known secret attributes such as the Message VPN replication-bridge password — set those out of band. Any other value you type into a prompt passes through the LLM like any other prompt content.

For security vulnerability reporting, see [SECURITY.md](.github/SECURITY.md).

## Disclaimer

This software is provided under the Apache License 2.0 on an "AS IS" basis, without warranties or conditions of any kind. See the [LICENSE](LICENSE) file for the full terms. Use it at your own risk.

If you have a Solace support contract, this project is covered through the usual [support@solace.com](mailto:support@solace.com) channel. Everyone else gets community support on a best-effort basis with no service-level commitment. See [Support](#support) for details.

You are responsible for ensuring your use of this server complies with the terms governing your event brokers and any laws, regulations, or policies that apply to you.

**Production event brokers.** This server issues real SEMP calls against the event brokers you configure, including production event brokers. Read operations add monitoring load; write operations (see [Tools](#tools)) change event broker state. Test against a non-production event broker before using it against production.

**AI-generated output.** This server is driven by AI assistants that interpret event broker data and decide which tools to call. AI models can misread data, draw wrong conclusions, and select the wrong tool or arguments. Review the server's responses before acting on them, and review every proposed write or destructive action before you allow it.

## License

This project is licensed under the Apache License 2.0 - see the [LICENSE](LICENSE) file for details.

Attribution and third-party components are listed in [NOTICE](NOTICE) and [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md).

Copyright 2024-2026 Solace Corporation. All rights reserved.
