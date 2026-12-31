<div align="center">

<img src="docs/icon.svg" width="88" height="88" alt="plugit-gateway">

# plugit-gateway

**Your APIs as MCP servers, one key each.**

`plugit-gateway` is a self-hosted **MCP gateway**, written in **Go** on [plugit-core](https://github.com/swayam5342/plugit-core). It turns API descriptions (OpenAPI, Swagger, Postman, GraphQL, HAR) into MCP servers at `/{tenant}/mcp`, gives **each client its own API key**, and serves **only the tools you choose**, read-only until you say otherwise.

[![Go](https://img.shields.io/badge/Go-1.26.7%2B-4cb3f0?style=flat-square&logo=go&logoColor=white&labelColor=0d3a55)](go.mod)
[![CI](https://img.shields.io/github/actions/workflow/status/swayam5342/plugit-gateway/ci.yml?style=flat-square&label=CI&color=4cb3f0&labelColor=0d3a55)](https://github.com/swayam5342/plugit-gateway/actions/workflows/ci.yml)
[![Docker](https://img.shields.io/badge/run%20with-Docker%20Compose-4cb3f0?style=flat-square&logo=docker&logoColor=white&labelColor=0d3a55)](#option-a-docker-compose-recommended)
[![Metrics](https://img.shields.io/badge/metrics-Prometheus-4cb3f0?style=flat-square&logo=prometheus&logoColor=white&labelColor=0d3a55)](#get-metrics---metrics)

[Run It](#running-the-gateway) &nbsp;&middot;&nbsp; [Configuration](#configuration) &nbsp;&middot;&nbsp; [Security](#security) &nbsp;&middot;&nbsp; [**plugit-core docs**](https://core.plugit.swayam.li)

</div>

<br>

## Table of Contents

| | |
| :--- | :--- |
| **Overview** | [How It Works](#how-it-works) &middot; [Features](#features) &middot; [Limits](#limits) |
| **Setup** | [Prerequisites](#prerequisites) &middot; [Running the Gateway](#running-the-gateway) &middot; [Option A: Docker Compose (Recommended)](#option-a-docker-compose-recommended) &middot; [Option B: Locally](#option-b-locally) &middot; [Connecting a Client](#connecting-a-client) |
| **Use** | [Configuration](#configuration) &middot; [Commands](#commands) &middot; [HTTP Routes](#http-routes) &middot; [Reloading](#reloading) |
| **Reference** | [Security](#security) &middot; [Verification & Testing](#verification--testing) |

<br>

## How It Works

| | Step | What happens |
| :---: | :--- | :--- |
| 1 | **Load** | Each tenant's API description is read from a file or URL and parsed in a separate process, so a hostile file can't crash the gateway. |
| 2 | **Choose** | Only the tools you list, or pick with `select`, are served, with your names, descriptions and policies. |
| 3 | **Check** | A request needs a known API key, and that key must be allowed to use the tenant. |
| 4 | **Call** | The gateway makes the upstream call with the tenant's own credential. The client never sees that credential, and the upstream never sees the client's key. |

<br>

## Features

| Feature | What it means |
| :--- | :--- |
| **A key per client** | Stored as a SHA-256 hash and limited to the tenants you list. |
| **Instant revocation** | Remove a key and its sessions and open streams are cut at the next reload. |
| **Separate sessions** | Every key has its own MCP server for each tenant, so one client can't use another's session. |
| **Read-only by default** | Writes need `confirm-writes` (the user is asked each time) or `full`. |
| **Upstream credentials** | Bearer, header, query, basic or OAuth client credentials, from an environment variable or a file. |
| **Reload without a restart** | Edit the config, a spec, a secret file or a certificate. A broken change is refused and the old config stays. |
| **Call log and metrics** | One JSON line per call with tenant, key, tool, outcome and time. Arguments aren't logged. Prometheus metrics on a separate address. |

<br>

## Limits

| Limit | Detail |
| :--- | :--- |
| **Rate limits are per key** | `rate_limit` applies to each key on its own. Ten keys at `60/min` can send the upstream 600 calls a minute. |
| **One instance** | Sessions live in memory, so don't load-balance over several copies. |
| **API keys only** | There is no OAuth sign-in for clients, and no web admin page. |

<br>

## Prerequisites

| Requirement | When |
| :--- | :--- |
| **Docker & Docker Compose** | Recommended. |
| **A domain pointing at the machine** | For the Compose setup: Caddy gets the certificate for it. |
| **Go 1.26.7+** | If running locally. |

<br>

## Running the Gateway

### Option A: Docker Compose (Recommended)

This runs the published image, `ghcr.io/swayam5342/plugit-gateway`, behind Caddy, which handles HTTPS. The example config serves three tools from the public Petstore demo.

**1. Clone and set the variables**

```bash
git clone https://github.com/swayam5342/plugit-gateway.git
cd plugit-gateway/example
export DOMAIN=mcp.example.com
export PETSTORE_TOKEN=any-value-works-for-the-demo
```

**2. Make an API key**

```bash
docker compose run --rm --no-deps gateway key alice-laptop
```

It prints the key once, and an entry with the key's hash. Put that hash in `config/gateway.json`, in place of the zeros.

**3. Start it**

```bash
docker compose up -d
curl https://$DOMAIN/healthz
# ok
```

> [!TIP]
> To move to another version, change the image tag in `docker-compose.yml`. To run your own changes instead, run `docker build -t plugit-gateway ..` and set `image: plugit-gateway`.

> [!NOTE]
> The example uses `confirm-writes`, and Petstore is a shared public demo: a write you confirm is really sent.

### Option B: Locally

**1. Install it and make a key**

```bash
go install github.com/swayam5342/plugit-gateway@latest
plugit-gateway key alice-laptop
```

**2. Write `gateway.json`**

Start from [`example/gateway.json`](example/gateway.json), and put your key's hash in it. To see which tools an API has:

```bash
plugit-gateway tools https://petstore3.swagger.io/api/v3/openapi.json
```

**3. Check it, then run it**

```bash
export PETSTORE_TOKEN=any-value-works-for-the-demo
plugit-gateway check
plugit-gateway serve
```

> [!TIP]
> In PowerShell, set the variable with `$env:PETSTORE_TOKEN = "any-value-works-for-the-demo"`.

### Connecting a Client

Any MCP client that speaks Streamable HTTP and can send a header works. For Claude Code:

```bash
claude mcp add --transport http petstore https://mcp.example.com/petstore/mcp \
  --header "Authorization: Bearer pgw_YOUR_KEY"
```

<br>

## Configuration

One JSON file, `gateway.json` by default. Relative paths in it start from its own folder. A setting it doesn't know is an error, so a typo can't be silently ignored.

<details open>
<summary><b>Example</b> (<code>gateway.json</code>)</summary>

```json
{
  "listen": "0.0.0.0:8443",
  "tls": {"cert": "cert.pem", "key": "key.pem"},
  "admin_listen": "127.0.0.1:9090",
  "keys": [
    {"name": "alice-laptop", "sha256": "<64 hex digits>", "tenants": ["petstore", "films"]}
  ],
  "tenants": {
    "petstore": {
      "spec": "https://petstore3.swagger.io/api/v3/openapi.json",
      "endpoint": "https://petstore3.swagger.io/api/v3",
      "mode": "confirm-writes",
      "rate_limit": "60/min",
      "credential": {"type": "bearer", "env": "PETSTORE_TOKEN"},
      "tools": {
        "GET /pet/{petId}": {"name": "get_pet"},
        "POST /pet": {"name": "add_pet", "rate_limit": "5/min"}
      }
    },
    "films": {
      "spec": "films.graphql",
      "endpoint": "https://films.example.com/graphql",
      "select": {"safety": ["read-only"]}
    }
  }
}
```

</details>

**The gateway**

| Setting | Default | What it does |
| :--- | :--- | :--- |
| `listen` | `127.0.0.1:8080` | The address to serve on. |
| `tls` | none | `cert` and `key`, PEM files. |
| `behind_proxy` | `false` | Says a proxy in front handles HTTPS. Without this or `tls`, only loopback addresses are allowed. |
| `admin_listen` | off | The address for `/metrics`. |
| `keys` | required | `name`, `sha256` and `tenants` for each client. |
| `tenants` | required | Tenant name to its settings. The name is part of the URL. |

**Each tenant**

| Setting | Default | What it does |
| :--- | :--- | :--- |
| `spec` | required | The API description: a file or an `http(s)` URL. |
| `format` | detected | `openapi`, `postman`, `har`, `graphql-sdl` or `graphql-introspection`. |
| `endpoint` | required | The API's base URL. The credential goes only to its origin. |
| `mode` | `read-only` | `read-only`, `confirm-writes` or `full`. |
| `tools` | none | Tool key to its overrides: `name`, `description`, `policy` (`allow`, `confirm`, `deny`), `rate_limit`, `response_fields`. `{}` keeps the generated values. |
| `select` | none | Filters: `tags`, `methods`, `safety` (`read-only`, `write`, `destructive`). It narrows `tools`, or picks from the whole API when `tools` is empty. |
| `rate_limit` | none | `N/sec`, `N/min` or `N/hour`, for each key. |
| `credential` | none | See below. |
| `timeout` | `30s` | How long an upstream call may take. |
| `allow_private` | `false` | Allows an API or spec on a private address, such as `10.0.0.5` or another container. |
| `allow_insecure` | `false` | Allows sending the credential over plain `http`. |

**Each credential**

| `type` | Needs | Sent as |
| :--- | :--- | :--- |
| `bearer` | | `Authorization: Bearer <secret>` |
| `header` | `header` | That header |
| `query` | `param` | That query parameter |
| `basic` | | Basic auth; the secret is `user:password` |
| `oauth` | `token_url`, `client_id`, optional `scopes` | A bearer token from the client credentials flow; the secret is the client secret |

Every type takes its secret from `env` (a variable's name) or `file` (a path), never from the config itself.

<br>

## Commands

| Command | What it does |
| :--- | :--- |
| `plugit-gateway serve [-config gateway.json] [-reload 10s]` | Runs the gateway. |
| `plugit-gateway check [-config gateway.json]` | Loads everything, then lists each tenant's tools and whether a call is allowed, confirmed or denied. |
| `plugit-gateway tools [-format F] [-allow-private] SPEC` | Lists the tool keys in an API description. |
| `plugit-gateway key NAME` | Makes an API key. |
| `plugit-gateway version` | Prints the version. |

<br>

## HTTP Routes

| Method | Route | Purpose | Auth |
| :--- | :--- | :--- | :--- |
| any | `/{tenant}/mcp` | The tenant's MCP server (Streamable HTTP) | `Authorization: Bearer <key>` |
| any | [`/healthz`](#get-healthz---health-check) | Health check | none |
| `GET` | [`/metrics`](#get-metrics---metrics) | Prometheus metrics, on `admin_listen` only | none |

A missing or unknown key gets `401`. A tenant the key may not use gets `404`, the same as one that doesn't exist.

### `GET /healthz` - Health Check

Answers `200` with `ok` while the gateway is running. It doesn't check the upstream APIs.

### `GET /metrics` - Metrics

| Metric | Labels |
| :--- | :--- |
| `plugit_gateway_call_duration_seconds` (count and sum) | `tenant`, `tool`, `outcome` |
| `plugit_gateway_auth_failures_total` | |
| `plugit_gateway_reloads_total` | `result` |

<br>

## Reloading

Every 10 seconds (`-reload`) the gateway looks for changes in the config, local specs, secret files and certificates.

| Change | Effect |
| :--- | :--- |
| A key is removed | Its sessions and open streams are cut at once. |
| A tenant changes | New sessions use it right away. Running calls get 30 seconds to finish, and clients then reconnect. |
| Nothing changed for a key and tenant | Its sessions carry on. |
| The new config is broken | It's logged as `reload failed`, and the old config keeps serving. |

> [!NOTE]
> A spec at a URL is fetched again only when some file changes. Environment variables, `listen`, `admin_listen` and turning `tls` on or off need a restart.

<br>

## Security

| Topic | What to know |
| :--- | :--- |
| **HTTPS** | The gateway refuses to listen beyond loopback without `tls` or `behind_proxy`, because API keys would travel in plain text. |
| **Metrics have no login** | Keep `admin_listen` on loopback or a private network. |
| **Private addresses** | Upstream calls to private networks are blocked unless the tenant sets `allow_private`. |
| **Secrets in logs** | Credentials are masked in results, errors and logs, and API keys are never logged. |
| **Revoked keys** | The client is cut off at once, but a call already sent upstream may still finish there. |

> [!IMPORTANT]
> Everyone holding a key acts with the tenant's one upstream credential. Give that credential only the access every one of those clients should have.

To report a vulnerability, see [SECURITY.md](SECURITY.md).

<br>

## Verification & Testing

```bash
go vet ./...
go test -race ./...
docker build -t plugit-gateway .
```

The tests use real MCP clients against fake APIs on this machine. They need no network.

Licensed under [Apache 2.0](LICENSE).
