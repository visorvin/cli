# Visor CLI

A scriptable command-line client for the [Visor Public API](https://api.visor.vin/v1/openapi.json): vehicle listings, facets, VIN detail, dealers, and dealer inventory.

The CLI is read-only. It is built for customer workflows, shell scripts, and AI agents that need compact JSON, explicit Markdown output, field selection, CSV export, dry-run previews, and repeatable checks against Visor data.

## Install

### macOS and Linux

Install the latest prebuilt binary without Go. For agent and CI contexts, install into a user-writable directory so the script does not need `sudo`:

```bash
BIN_DIR="$HOME/.local/bin" sh -c 'curl -fsSL https://raw.githubusercontent.com/visorvin/cli/main/install.sh | sh'
```

For an interactive system-wide install, omit `BIN_DIR`. The installer defaults to `/usr/local/bin` and may prompt for `sudo`:

```bash
curl -fsSL https://raw.githubusercontent.com/visorvin/cli/main/install.sh | sh
```

### Windows

Download the latest Windows zip from GitHub Releases, extract `visor.exe`, and add it to your `PATH`:

```text
https://github.com/visorvin/cli/releases/latest
```

### From source

Developers who already have Go installed can build from source:

```bash
go install github.com/visorvin/cli/cmd/visor@latest
go install github.com/visorvin/cli/cmd/visor-mcp@latest
```

## Authentication

Sign in through your browser:

```bash
visor login
visor doctor
```

`visor login` prints a link and a short code, opens the link in your browser, and waits while you approve the code. It then stores an API key in `~/.config/visor/config.toml` and never prints the key. `visor auth login` is the same command.

| Flag | Effect |
| --- | --- |
| `--email you@example.com` | Name the account you will sign in with. |
| `--no-browser` | Print the link without opening it. The CLI also skips the browser over SSH and on Linux with no display. |
| `--no-wait` | Report the sign-in and exit instead of waiting. |
| `--timeout 90s` | Wait this long for approval. The default is until the code expires. |

### Sign-in for agents

With `--json`, `--agent`, `--no-input`, or `--yes`, `visor login` opens no browser and prints one JSON object per line: the pending sign-in, then the result.

```bash
visor login --agent
```

```json
{"status":"pending","verification_uri":"https://visor.vin/connect","verification_uri_complete":"https://visor.vin/connect?code=BCDF-GHJK","user_code":"BCDF-GHJK","expires_in":900}
{"status":"approved","config_path":"/home/you/.config/visor/config.toml"}
```

Show the person `verification_uri_complete` and `user_code`. The code is good for `expires_in` seconds.

A shell with a short command limit can sign in across several runs. The pending sign-in is saved beside the config file, in `~/.config/visor/config.toml.pending-login.json`, and every later `visor login` resumes it and prints the same link and code until it ends:

```bash
visor login --agent --no-wait        # start, print the pending sign-in, exit 0
visor login --agent --timeout 60s    # check for up to 60 seconds; repeat while it exits 9
```

`--no-wait` on a sign-in that is already pending checks it once.

| Outcome | Last `status` printed | Exit code |
| --- | --- | --- |
| Approved; key stored | `approved` | 0 |
| Still pending, with `--no-wait` | `pending` | 0 |
| Declined in the browser | `denied` | 4 |
| Already used or revoked | `invalid` | 4 |
| Code expired | `expired` | 8 |
| `--timeout` passed; run `visor login` again | `pending` | 9 |

`visor auth status` and `visor doctor` show a pending sign-in. `visor auth logout` discards it along with the stored key.

### API keys for CI

Where no person can approve a sign-in, set a Visor API key in the environment:

```bash
export VISOR_API_KEY="your-key-here"
visor doctor
```

Or store one locally. Pipe it over stdin so it does not appear in process arguments:

```bash
printf '%s' "$VISOR_API_KEY" | visor auth set-token --stdin
visor auth status
```

At a terminal, `visor auth set-token` prompts for the key without echoing it. When `VISOR_API_KEY` is set, it is used instead of the stored key.

Config is stored at `~/.config/visor/config.toml`. Local cache/data lives under `~/.cache/visor`, `~/.local/share/visor`, and `~/.visor` depending on feature.

## Quick Start

```bash
# Verify credentials and connectivity.
visor doctor

# Search listings with full JSON.
visor listings list --make ford --model mustang --max-price 20000 --limit 10 --json --no-input --no-color --yes

# Search listings with compact agent output. Listing fields use miles and vdp_url.
visor listings list --make ford --model mustang --max-price 20000 --limit 10 --agent \
  --select id,vin,year,make,model,price,miles,vdp_url

# Inspect available segment buckets.
visor facets --make toyota --model camry --state CA --facets year,trim,inventory_type --json

# Look up a VIN.
visor vins 3TMAZ5CN0PM207381 --json \
  --select results.data.vin,results.data.status,results.data.latest_listing.price,results.data.build

# Search dealers.
visor dealers list --state CA --make toyota --limit 5 --json \
  --select results.data.dealer_id,results.data.name,results.data.city,results.data.state

# Filter by installed options. --options-packages matches manufacturer option codes;
# --option-slug matches OpenSpec option slugs. The two filters are separate.
visor facets --make ford --model f-150 --facets options_packages --json
visor listings list --make ford --model f-150 --options-packages 153 --sort -listed_at --agent
visor listings list --make ford --model f-150 --option-slug <slug> --agent

# Search a dealer group's inventory, or exclude dealers and groups.
visor listings list --dealer-group-id dg:autonation --state TX --agent
visor listings list --make toyota --exclude-dealer-group-id dg:autonation --agent
```

## Commands

| Command | Endpoint |
| --- | --- |
| `visor listings list` | `GET /v1/listings` |
| `visor listings get <listing_id>` | `GET /v1/listings/{listing_id}` |
| `visor facets` | `GET /v1/facets` |
| `visor vins <vin>` | `GET /v1/vins/{vin}` |
| `visor dealers list` | `GET /v1/dealers` |
| `visor dealers get <dealer_id>` | `GET /v1/dealers/{dealer_id}` |
| `visor dealers listings list <dealer_id>` | `GET /v1/dealers/{dealer_id}/listings` |

Run `visor --help` or `visor <command> --help` for complete flags.

## Agent Usage

All endpoint commands support common output controls:

```bash
visor listings list --json
visor listings list --json --select vin,price
visor listings list --markdown
visor listings list --csv
visor listings list --dry-run
visor listings list --agent
```

`--agent` expands to JSON, compact output, no prompts, no color, and yes-to-confirmations. That keeps the default agent contract parseable for scripts and tools. Use `--markdown` when you want transcript-friendly Markdown instead; `--agent --markdown` gives compact Markdown while preserving the other agent defaults. For listing rows, compact output keeps useful fields such as `vin`, `year`, `make`, `model`, `price`, `miles`, `dealer_name`, and `vdp_url`, and omits `photo_urls` unless you request full JSON without compact mode.

Responses are wrapped with provenance:

```json
{
  "meta": {"source": "live"},
  "results": {"data": []}
}
```

For standard list responses, `--select` accepts row-relative fields such as `id,vin,year,price,miles`. Full paths such as `results.data.vin` still work. Unknown selected fields fail with a validation error that lists valid field paths; use `miles` rather than `mileage`, and `vdp_url` rather than `url` for listing rows.

## MCP

The optional MCP server exposes the same read-only API surface for agent hosts:

```bash
visor-mcp --help
```

For Claude Desktop-style JSON config:

```json
{
  "mcpServers": {
    "visor": {
      "command": "visor-mcp",
      "env": {
        "VISOR_API_KEY": "<your-key>"
      }
    }
  }
}
```

## Updating From the OpenAPI Spec

This repo is generated-but-owned code. The Visor OpenAPI spec remains the source of truth for endpoint shape, but this repo owns product naming, release config, docs, and any hand-applied compatibility fixes.

To refresh after the API spec changes:

```bash
./scripts/update-from-openapi.sh
```

The script:

1. Runs Printing Press against `https://api.visor.vin/v1/openapi.json`.
2. Copies the fresh generated CLI into a temporary directory.
3. Reapplies Visor productization: binary name `visor`, module `github.com/visorvin/cli`, MCP binary `visor-mcp`, customer-facing docs, secure auth handling, agent-output fixes, and the current sync compatibility patch. It drops the generator's generic `tail` and `analytics` commands, and it fails when a guarded patch (sync resources, dealer inventory `dealer_id`, dropped commands) no longer matches the generator output.
4. Replaces this repo's generated code and spec files.
5. Runs `go test ./...` and builds `visor` and `visor-mcp`.

Review the resulting diff before committing.

The generator runs `govulncheck`, which fails when the Go toolchain it selects has known standard-library vulnerabilities. If that happens, pin a patched toolchain, for example `GOTOOLCHAIN=go1.26.6 ./scripts/update-from-openapi.sh`.

## Development

```bash
make build
make test
make build-mcp
```

Live smoke test with a read-only key:

```bash
VISOR_API_KEY="$VISOR_API_KEY" visor listings list --limit 1 --json
```

`visor login` signs in against `https://mcp.visor.vin`. Set `VISOR_AUTH_URL` to use another authorization server.

## Release

This repo includes a GoReleaser config for `visor` and `visor-mcp` binaries across macOS, Linux, and Windows.

```bash
scripts/release.sh v1.0.1
```

The release script runs local preflight checks, creates and pushes the tag, waits for the GitHub Actions release workflow, verifies the GitHub Release, and smoke-tests `install.sh` against the published assets.
