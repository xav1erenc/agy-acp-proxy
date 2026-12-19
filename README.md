# agy-acp-proxy

A local ACP-native proxy that lets one ACP client pool several independently
authenticated `agy` accounts while keeping each session pinned to one account.
It is **not** an OpenAI-compatible adapter: the client speaks ACP JSON-RPC to
the proxy, and the proxy speaks ACP to the official `agy acp` worker processes.

## How it works

- A per-user local daemon owns account scheduling, session records, transcripts,
  and quota-triggered migration.
- `agy-acp-proxy acp` is a transparent stdio shim that forwards raw ACP lines to
  the daemon over a private Unix-domain socket (named pipe on Windows). It
  auto-starts the daemon on first use.
- Each `initialize` connection lazily starts its own `agy acp` worker per
  account, with that account's isolated `HOME`. Workers and capabilities are
  never shared between client connections.
- New sessions are placed on an enabled, signed-in, non-cooling account using
  smooth weighted round-robin. Once created, a session stays on its account.
- When a prompt fails with a high-confidence quota/rate-limit error, the
  session is migrated to another eligible account under the **same public
  session ID**. With no prior progress the original prompt is resent verbatim;
  with prior progress a bounded continuation capsule is sent.
- The proxy keeps a canonical transcript per public session, so `session/load`
  replays history exactly once even after a migration (upstream replay is
  suppressed).
- OAuth credentials are never read, copied, or extracted. Authentication always
  goes through the official `agy` CLI. The proxy only checks whether an official
  token metadata file exists and is non-empty.

## Build

Requires Go 1.24 or newer. For a full build (dashboard assets plus binary):

```sh
scripts/build.sh
```

The script runs `npm ci` and `npm run build` in `web/` to regenerate
`internal/webui/dist`, then builds `bin/agy-acp-proxy`. It prefers
`/opt/go/bin/go` when present (override with `GO=...`) and accepts
`--skip-web`, `--web-only`, `--no-install`, and `-o/--output PATH`.

For a Go-only build:

```sh
go build -o bin/agy-acp-proxy ./cmd/agy-acp-proxy
```

For development, `go run ./cmd/agy-acp-proxy ...` works too. The tests use a
deterministic fake agent in `cmd/fake-agy`.

## Quick start

```sh
# 1. Add an account. By default this creates a managed home under the data
#    directory and immediately runs the official `agy` sign-in flow.
agy-acp-proxy account add work --weight 2

# 2. Add another account without signing in yet, then log in later.
agy-acp-proxy account add personal --no-login
agy-acp-proxy account login personal

# 3. Check accounts and usage (usage calls `agy usage --json`).
agy-acp-proxy account list
agy-acp-proxy account status

# 4. Point your ACP client's agent command at:
agy-acp-proxy acp
```

The shim starts the daemon automatically if it is not running. Daemon control
is also available explicitly:

```sh
agy-acp-proxy daemon start
agy-acp-proxy daemon status
agy-acp-proxy daemon stop
```

`agy-acp-proxy acp --account personal` pins that shim to one account for
debugging. Pinned shims do not load-balance or migrate.

### Using with OpenCode (`opencode-antigravity-acp`)

The shim is a drop-in replacement for `agy acp`, so any ACP client that lets
you set the agent command can use `agy-acp-proxy acp`. For
[opencode-antigravity-acp](https://github.com/system1970/opencode-antigravity-acp),
which spawns `agy acp --stdio --process-per-session`, point its `AGY_BIN`
override at this binary in the environment of the OpenCode service (and
desktop app, if you use it):

```sh
# Install the plugin (adds it to ~/.config/opencode/opencode.json)
opencode plugin add opencode-antigravity-acp

# Persist AGY_BIN in the OpenCode service config
opencode service set env AGY_BIN /absolute/path/to/agy-acp-proxy

# Or, for a systemd user session / desktop app:
# ~/.config/environment.d/agy-acp-proxy.conf
# AGY_BIN=/absolute/path/to/agy-acp-proxy
```

Then restart OpenCode (`opencode service restart` for the CLI service, then
reopen any active TUI/desktop session). Check with `opencode plugin list` and
`opencode service get`. The proxy accepts and ignores agy's process-model flags (`--stdio`,
`--process-per-session`, `--dangerously-skip-permissions`, `--add-dir`), and
routes each ACP session through the daemon's pooled accounts. Sign in with
`agy-acp-proxy account login NAME`; the plugin's `authenticate` call is
answered as ACP-managed and ignored, and ambient `GEMINI_API_KEY` /
`GOOGLE_API_KEY` / `GOOGLE_APPLICATION_CREDENTIALS` are scrubbed from workers
so each account always uses its own OAuth login.

### Existing agy homes

To reuse an existing isolated `agy` home without copying credentials:

```sh
agy-acp-proxy account import old-work --home /path/to/home --weight 1
```

`account import` references the directory in place. `account remove` never
deletes an imported home; `--delete-home` only deletes homes managed under
`<data-dir>/accounts/`.

### Account management

```sh
agy-acp-proxy account add NAME [--weight N] [--no-login] [--binary PATH]
agy-acp-proxy account login NAME [--binary PATH]
agy-acp-proxy account import NAME --home PATH [--weight N]
agy-acp-proxy account list
agy-acp-proxy account status [NAME] [--no-usage]
agy-acp-proxy account weight NAME N
agy-acp-proxy account enable NAME
agy-acp-proxy account disable NAME
agy-acp-proxy account remove NAME [--force] [--delete-home]
```

Changes to the config through the CLI notify a running daemon to reload. The
daemon also watches the config file for external edits.

### Web dashboard

The daemon embeds a local web dashboard (React SPA served from the binary) for
operating the proxy: a status overview (uptime, connections, live sessions,
per-account state), full account management (add, weight, enable/disable,
remove, usage), and a view of live sessions. It talks to the same HTTP API the
CLI uses, and nothing leaves the machine.

```sh
agy-acp-proxy dashboard          # print the dashboard URL (auto-starts the daemon)
agy-acp-proxy dashboard --open   # also open it in your browser
```

By default the dashboard listens on `127.0.0.1:7391` and is enabled. Disable or
re-bind it in the config:

```yaml
dashboard:
  enabled: true
  addr: 127.0.0.1:7391
```

The bind address must stay on loopback (`127.0.0.0/8` or `::1`); the daemon
refuses to start with a routable address. The UI is meant for a browser on the
same machine — there is no authentication beyond that. Loopback `Host` headers
are enforced (DNS-rebinding protection), and mutating API calls require an
`X-Agy-Dashboard: 1` header, which cross-site requests cannot set without a
preflight that is never answered. The dashboard never reads account token
files; usage numbers come from `agy usage --json`.

Frontend development lives in `web/` (Vite + React + TypeScript + Tailwind +
shadcn). `cd web && npm ci && npm run build` regenerates `internal/webui/dist`,
which is embedded into the binary with `go:embed`; commit the result. The dev
server proxies `/api` to a running daemon if you want hot reload.

## Configuration

By default the config file is `$XDG_CONFIG_HOME/agy-acp-proxy/config.yaml`
(falling back to the OS user config directory). Data lives under
`~/.local/share/agy-acp-proxy` or `$XDG_DATA_HOME/agy-acp-proxy`; the socket
lives in `$XDG_RUNTIME_DIR/agy-acp-proxy/` when that variable is set. Set
`AGY_ACP_PROXY_HOME=/some/dir` to relocate the config, data, state, socket,
lock, PID, log, accounts, transcripts, and cold store under one directory
(used for tests and parallel installations).

See `config.example.yaml` for a complete annotated example. Defaults:

| Key | Default | Notes |
| --- | --- | --- |
| `daemon.agy_binary` | `agy` | Official CLI path |
| `daemon.socket` | (derived) | Optional; relative paths resolve beside the config |
| `daemon.idle_worker_ttl` | `30m` | Retire idle per-connection workers |
| `daemon.detached_session_ttl` | `168h` | Forget detached sessions after this |
| `daemon.startup_timeout` | `30s` | `agy acp` initialize handshake timeout |
| `daemon.shutdown_grace` | `3s` | Worker termination grace |
| `daemon.max_message_bytes` | `67108864` | Minimum 1024 |
| `daemon.max_workers` | `0` | `0` means unlimited; when full, idle workers are evicted |
| `daemon.log_level` | `info` | Reserved |
| `daemon.persist_transcripts` | `true` | Canonical transcript per public session |
| `migration.enabled` | `true` | Quota-triggered migration |
| `migration.capsule_budget_tokens` | `2000` | Minimum 200; byte budget is 4x tokens |
| `migration.hot_tail_turns` | `1` | Recent completed turns kept verbatim in capsule |
| `migration.cold_store_ttl` | `24h` | Cold snapshot retention |
| `migration.after_tool_calls` | `continue` | or `fail` (strict) |
| `migration.max_attempts` | `3` | Destination accounts tried per migration |
| `migration.quota_cooldown` | `5m` | Source account cooldown after quota error |
| `migration.write_cold_store` | `true` | Write journal snapshots for migration |
| `migration.llm_summary` | `false` | Must stay false; LLM summaries are not implemented |
| `dashboard.enabled` | `true` | Serve the embedded web dashboard |
| `dashboard.addr` | `127.0.0.1:7391` | Loopback-only bind address; `:0` picks an ephemeral port |

Accounts live in `accounts:` with immutable `id`, unique case-insensitive
`name`, absolute isolated `home`, positive `weight`, and optional `enabled`.

### Migration modes

- `after_tool_calls: continue` (default): migrate even if the interrupted turn
  already made tool calls. The continuation capsule marks incomplete tools as
  uncertain so the new account verifies their effects.
- `after_tool_calls: fail`: if the interrupted turn has tool activity, return
  the quota error instead of migrating. Turns with no tool activity still
  migrate.
- Only quota/rate-limit errors trigger migration. Auth/generic errors are
  surfaced to the client. `session/cancel` is routed to the active upstream
  prompt and cancels a migration in progress without switching the route.
- A capsule is bounded by `capsule_budget_tokens` and includes the active
  request, pending plan items, interrupted-turn progress, a hot tail of recent
  turns, and a cold snapshot reference. No raw tool payloads or inline media
  are included.

## Platform notes

- **Linux/macOS**: primary targets. Unix-domain socket is user-only (`0600`);
  daemon runs under an exclusive advisory lock. Workers run in their own process
  group so retirement reaches child processes.
- **Windows**: builds and uses owner-only named pipes (`go-winio`) with a lock
  file and control-channel shutdown. It is implemented on a best-effort basis
  and has not been verified interactively; if the control channel fails,
  `daemon stop` falls back to terminating the PID from the PID file.
- **Interactive login**: `account add`/`account login` run the official `agy`
  in the foreground with the account's isolated `HOME`. On a terminal the
  caller's terminal is attached directly, so agy drives its own sign-in flow
  exactly as it would standalone. When stdin is not a terminal (a piped or
  GUI-driven invocation), agy instead runs on a private pseudo-terminal: its
  output and your input are relayed, the login-method prompt is answered
  automatically, and the sign-in URL agy hands to `$BROWSER` is captured —
  printed on stderr and opened with your real browser (`$BROWSER`, else
  `xdg-open`/`open`). You then paste the OAuth callback URL or code back as
  usual; with a piped stdin that means writing it to the process's stdin.
  In a headless session, copy the URL agy prints into a browser on another
  machine. Manual fallback is always available:

  ```sh
  HOME=/path/to/account/home USERPROFILE=/path/to/account/home agy
  ```

## Security and privacy

- Each account uses its own home directory and environment overlay; inherited
  identity variables (`HOME`, `USERPROFILE`, desktop keyring bus) are removed so
  a worker cannot fall back to the operator's shared login.
- Token files are never opened by the proxy; `SignedIn` checks only file
  metadata (regular, non-empty file).
- The proxy only launches the official `agy` CLI and never calls private
  Antigravity HTTP endpoints.
- Config, state database (`state.db`), transcripts, cold snapshots, account
  homes, control socket/named pipe, and logs are created with private
  permissions.

## Development and testing

```sh
go test ./...
go test -race ./...
go vet ./...
GOOS=windows GOARCH=amd64 go build ./...
GOOS=darwin GOARCH=arm64 go build ./...
```

`internal/daemon` integration tests build `cmd/fake-agy` and exercise weighted
pinning, migration with and without partial progress, tool-in-progress strict
mode, cancellation during handoff, config-op replay, reverse permission
requests, transcript replay on `session/load`, concurrent client isolation,
CLI account management, PTY and direct-attach login flows, shim auto-start,
runtime config reload, and daemon start/stop. `fake-agy` is test-only and not
part of the shipped CLI.

## Limitations

- ACP only; no OpenAI-compatible API.
- One daemon per proxy home.
- `migration.llm_summary` is intentionally rejected; capsules are deterministic
  and local.
- Worker sign-in requires the real `agy` CLI and OAuth; tests use `fake-agy`.
- Detached session cleanup and cold snapshot expiry are best-effort background
  sweeps.
