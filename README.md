# CC Bridge

CC Bridge is a lightweight, local HTTP bridge for Claude Code. It supports two independent execution modes:

- **Stateful:** Connect to an existing session's cross-session messaging inbox. Keep working in Claude Code Desktop (CCD) or the terminal while an authenticated local client sends instructions to the same session.
- **Stateless:** Start a fresh, headless Claude Code invocation for a single request through a named execution profile, with no persisted conversation or session to resume.

The bridge requires no separate runtime, container, database, or task queue. To keep resident memory low it runs on two processors unless `GOMAXPROCS` is set. Stateless runs launch a Claude CLI process on demand. Stateful messaging uses a Claude session that is already running.

## Requirements

- Windows, Linux, or macOS. Native Windows is the platform validated with CCD so far. Linux and macOS builds are experimental until live interoperability is verified.
- Go, as specified in `go.mod`, when building from source.
- For stateful messaging, Claude Code cross-session messaging support (v2.1.234 or newer on Windows, v2.1.224 or newer on Linux/macOS) and a running session that permits inbound messages.
- For stateless execution, an authenticated Claude Code CLI (v2.1.259 or newer) on the machine running the bridge.

The bridge is experimental. The local IPC protocol is version-dependent. Cross-session messaging is an [official Claude Code feature](https://code.claude.com/docs/en/cross-session-messaging), but the complete wire format is not a stable public API. See the [independent peer inbox protocol notes](https://github.com/nwverse/persona/blob/main/docs/integrations/claude-integration.md) for implementation details. A direct message into a live CCD session was validated on Windows with Claude Code 2.1.355 during development. Run a smoke test after Claude Code updates.

## Build and run

```powershell
go test ./...
go build -o cc-bridge.exe ./cmd/cc-bridge

$bytes = New-Object byte[] 32
$rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
$rng.GetBytes($bytes)
$rng.Dispose()
$env:CC_BRIDGE_TOKEN = [Convert]::ToBase64String($bytes)
.\cc-bridge.exe --allow coordinator
```

Keep that shell open. Use the same token in your local client.

| Option | Description |
| --- | --- |
| `--listen` | HTTP address, defaults to `127.0.0.1:7432`. |
| `--allow` | Comma-separated permitted session names or IDs. `*` explicitly permits every discovered session. Required when stateless profiles are absent. |
| `--config` | Optional path to a TOML configuration file. Explicit flags override file settings. |
| `--config-dir` | Claude Code configuration directory for session discovery and stateless CLI authentication/settings. |
| `--token` | Full-access API bearer token, at least 16 bytes. Prefer the `CC_BRIDGE_TOKEN` environment variable to keep it out of process arguments. |
| `--state-dir` | Directory for the audit log and restart state. Defaults to `cc-bridge` in the user configuration directory (`%AppData%` on Windows). Use one directory per running bridge. |
| `--transcript` | Expose session transcripts and uncorrelated replies. Off by default. |

Example configuration (`bridge.toml`):

```toml
[server]
host = "127.0.0.1"
port = 7432

[sessions]
allow = ["coordinator"]
```

Run `cc-bridge --config bridge.toml` with `CC_BRIDGE_TOKEN` set.

### Clients and scopes

`CC_BRIDGE_TOKEN` keeps working as before: it is a client named `default` with every scope. To give each consumer its own token, declare clients in the configuration file:

```toml
[clients.dot]
token_env = "CC_BRIDGE_TOKEN_DOT"   # name must start with CC_BRIDGE_
scopes = ["read", "send"]

[clients.dashboard]
token_sha256 = "<64 hex characters>"   # SHA-256 of the token; the file holds no secret
scopes = ["read"]
```

| Scope | Allows |
| --- | --- |
| `read` | List and inspect sessions, read events and SSE, list profiles and runs. |
| `send` | Send messages and interrupt sessions. |
| `run` | Start and cancel stateless runs. |

A client usually needs `read` together with `send` or `run` to see the outcome. A valid token without the required scope gets HTTP 403. To revoke a client, delete its section and restart the bridge; other tokens are unaffected. To migrate from the single token, add the clients, move each consumer to its own token, then stop setting `CC_BRIDGE_TOKEN`, `--token` and `[server].token`.

Generate a token and its digest in PowerShell 7:

```powershell
$token = [Convert]::ToBase64String([Security.Cryptography.RandomNumberGenerator]::GetBytes(32))
[Convert]::ToHexString([Security.Cryptography.SHA256]::HashData([Text.Encoding]::UTF8.GetBytes($token))).ToLower()
```

Scopes separate API clients from each other. They do not protect against other software running under your own user account, which can read the bridge's files and reach Claude's inbox directly.

### State on disk

The state directory is readable only by your user account.

| File | Contents | Bound |
| --- | --- | --- |
| `audit.jsonl` | One JSON line per submission, delivery status, reply and run request: time, client, target session, message ID and text. | 5 MiB plus two rotated files. |
| `requests.jsonl` | Session ID, message ID and a digest of the text, so that replies and retries still match after a restart. | 256 KiB plus one rotated file. |
| `callback-name` | The random name of the callback address. | 32 characters. |

The audit log holds message and reply text in clear. Run results are not recorded. If a submission cannot be recorded, it is not sent. Configure or disable it with:

```toml
[audit]
enabled = true
max_bytes = 5242880   # 64 KiB to 1 GiB
backups = 2           # 0 to 20
```

The listener is restricted to localhost. Keep the token private and do not expose the bridge to a network or configure a public tunnel. Messages can ask the receiving Claude to perform work under its existing permissions.

## HTTP API

Use `Authorization: Bearer <token>` on API requests, with a token that has the [scope](#clients-and-scopes) for the route. For stateful messaging, supply a session's exact ID returned by `/sessions`. Session selection is constrained by the configured allowlist. For stateless execution, supply a configured name returned by `/profiles`.

| Method and route | Operation |
| --- | --- |
| `GET /health` | Service health. |
| `GET /sessions` | Discover allowed, active sessions. |
| `GET /sessions/{id}` | Inspect an allowed session. |
| `POST /sessions/{id}/messages` | Send an instruction. |
| `GET /sessions/{id}/messages` | Read bounded events tied to your messages (plus transcript when enabled). Use `after` to continue incrementally. |
| `GET /sessions/{id}/events` | Subscribe to server-sent events (SSE). |
| `POST /sessions/{id}/interrupt` | Ask a busy or waiting session to stop its current work. |
| `GET /profiles` | List configured stateless profiles and their public metadata. |
| `POST /runs` | Start a stateless run from a configured profile. |
| `GET /runs` | List recent stateless runs. |
| `GET /runs/{id}` | Retrieve status and result of a stateless run. |
| `POST /runs/{id}/cancel` | Cancel a running stateless invocation. |

### Stateful example

```powershell
$base = 'http://127.0.0.1:7432'
$headers = @{ Authorization = "Bearer $env:CC_BRIDGE_TOKEN" }
Invoke-RestMethod "$base/sessions" -Headers $headers

# Copy the exact session ID returned above.
$id = '<session-id>'
$body = @{ message = 'Report your current status.' } | ConvertTo-Json
Invoke-RestMethod "$base/sessions/$id/messages" -Headers $headers -Method Post -ContentType 'application/json' -Body $body
Invoke-RestMethod "$base/sessions/$id/messages" -Headers $headers
curl.exe -N -H "Authorization: Bearer $env:CC_BRIDGE_TOKEN" "$base/sessions/$id/events"
```

The response carries the `message_id`. Supply your own `message_id` to make retries idempotent; the bridge remembers up to 128 recent submissions per session, including across restarts while they remain in `requests.jsonl`. Always check the returned delivery status and subsequent events before deciding whether to retry.

## Stateful delivery and replies

The bridge discovers the IPC address from Claude Code session metadata and writes a peer message into that session's authenticated named pipe. Successfully writing to the pipe establishes transport acceptance only. Claude Code can hold, refuse, or deliver the message later, depending on the session's inbound policy and current work. The model may process a delivered message between tool calls or begin a new turn if idle.

The bridge appends the message ID to every message, with an instruction to answer through `SendMessage` with `cc-bridge-reply:<message_id>` on the first line. Clients do not add it themselves. Answering is still up to Claude. A matching reply is marked `processed` and carries `reply_to`. This means Claude responded to the request; it does not attest completion of external work. A transcript peer message matching the submission ID is reported as `delivered`.

By default, `/messages` and `/events` return only what is tied to a submitted message: submission status, delivery notices and matching replies. Delivery events carry no text. Replies without a matching header are written to the audit log and hidden. With `--transcript` or `transcript = true` under `[sessions]`, clients also get the session transcript and uncorrelated replies (marked `received`). This applies to every client with the `read` scope, and clients with that scope see each other's messages.

The callback address stays the same across restarts, so a reply to an earlier message still arrives and matches. A reply sent while the bridge is stopped is lost unless Claude sends it again. The bridge retains up to 128 events per observed session, with up to 32 sessions in memory. Events are not restored after a restart; sequence numbers keep increasing, so an `after` cursor remains valid.

`/interrupt` sends a high-priority instruction asking the model to stop. This is cooperative and can start another turn if the session becomes idle before it arrives. The native peer inbox exposes no documented hard-cancellation operation. Use the stop button in Claude Code Desktop when immediate cancellation is required.

## Stateless execution

Stateless profiles are opt-in. Configure one or more profiles under `[runs.profiles.<name>]` in your local TOML file. When profiles are configured, you may omit `[sessions]` entirely to operate without a Desktop or terminal session.

Each request starts a fresh local Claude CLI process using its existing authentication, without resuming or modifying a CCD conversation. Native Windows validation with Claude CLI 2.1.348 (Haiku) confirmed two successful model responses, distinct session IDs, and no persisted conversation transcripts. The runner supplies the prompt through standard input and uses `--print`, `--output-format json`, `--no-session-persistence`, and `--permission-prompts none`. See the [Claude Code headless documentation](https://code.claude.com/docs/en/headless) and [CLI reference](https://code.claude.com/docs/en/cli-reference).

### Configuration

Copy [`examples/bridge.toml`](examples/bridge.toml) to `bridge.toml` (ignored by Git), then set the workspace path to an existing directory. This example gives a generic daily-diary collector read-only built-in tools and a bounded execution budget.

```toml
[runs]
max_concurrent = 2

[runs.profiles.daily-diary]
workdir = 'C:\path\to\your\notes'
model = 'sonnet'
system_prompt = 'Collect and summarize the requested information from the workspace. Return a concise factual report.'
tools = ['Read', 'Glob', 'Grep']
allowed_tools = ['Read', 'Glob', 'Grep']
permission_mode = 'manual'
max_turns = 10
timeout_seconds = 120
```

Start the bridge with your API token set:

```powershell
.\cc-bridge.exe --config bridge.toml
```

| Configuration field | Behavior |
| --- | --- |
| `[runs].executable` | Optional absolute path to a local Claude executable. Defaults to `claude` resolved on `PATH`. |
| `[runs].max_concurrent` | Global concurrent run limit, 1-8, default 2. Additional submissions are rejected while capacity is exhausted. |
| `workdir` | Required absolute path to an existing directory. |
| `model` | Optional Claude model identifier. Omit to use the CLI's model selection. |
| `system_prompt` | Optional profile-defined instructions for the run. |
| `tools` | Available built-in tool names. Empty or omitted disables built-in tools. |
| `allowed_tools` | Claude permission rules to preapprove the listed tool calls. Defaults to no additional preapprovals. |
| `permission_mode` | Defaults to `manual`; supported values are `manual` (or `default`), `plan`, `acceptEdits`, `dontAsk`, and `auto`. Unresolved permission requests are denied in unattended runs. |
| `setting_sources` | Optional subset of `user`, `project`, and `local`. Empty or omitted excludes these settings sources. Managed settings still apply. |
| `mcp_config` | Optional absolute path to a local MCP configuration file. Only explicitly configured MCP servers are loaded. |
| `enable_skills` | Defaults to false. Enable CLI skills and slash commands for trusted profiles only. |
| `max_turns` | Maximum model/tool turns, 1-100, default 10. |
| `timeout_seconds` | Run timeout, 1-3600 seconds, default 120. |
| `max_budget_usd` | Optional Claude CLI budget limit between 0 and 1000 USD. Zero or omission leaves this limit unset. |
| `json_schema` | Optional inline JSON object as a TOML string for schema-constrained output. |
| `max_output_bytes` | Maximum captured output, 1024-1048576 bytes, default 262144 (256 KiB). |

The local operator defines profiles. The HTTP request accepts exactly two fields: `profile` (a configured name) and `message` (the requested task, at most 64 KiB). Configure trusted working directories, tools, settings, and MCP servers. Stateless execution disables conversation persistence and uses the host operating system's access permissions. Enabled tools can produce lasting side effects, and the CLI may write operational logs or access external systems. Authentication and managed policies are inherited from the underlying Claude installation. Runs can consume Claude subscription or API usage according to that installation's credentials.

### Submit and poll a run

```powershell
$base = 'http://127.0.0.1:7432'
$headers = @{ Authorization = "Bearer $env:CC_BRIDGE_TOKEN" }

Invoke-RestMethod "$base/profiles" -Headers $headers

$body = @{
    profile = 'daily-diary'
    message = "Collect today's relevant notes and return a factual summary."
} | ConvertTo-Json

$run = Invoke-RestMethod "$base/runs" -Headers $headers -Method Post -ContentType 'application/json' -Body $body
while ($run.status -eq 'running') {
    Start-Sleep -Seconds 1
    $run = Invoke-RestMethod "$base/runs/$($run.id)" -Headers $headers
}
$run | ConvertTo-Json -Depth 12
```

`POST /runs` returns HTTP 202 with a run ID and a `Location` header pointing to `/runs/{id}` as soon as the invocation is accepted. Run status is `running`, `succeeded`, `failed`, `canceled`, or `timed_out`. Poll the run ID to retrieve the terminal record. Complete JSON from the CLI appears in `result`. Truncated output or an incomplete JSON response yields a failed run and captured text in `output`, if available. Records also include timestamps, any exit code and error, and the `truncated` flag. Failed runs can include up to 16 KiB of `stderr` and a `stderr_truncated` flag. Results and diagnostics can contain workspace data; keep the API token private. The terminal status reflects CLI execution. Verify factual claims in generated reports independently.

Use `GET /runs` to list recent in-memory records, newest first. Up to 32 runs are retained; older completed records are evicted and results are lost when the bridge restarts. Each accepted submission starts a distinct invocation. Use the returned ID to check progress.

Cancel a running invocation with:

```powershell
Invoke-RestMethod "$base/runs/$($run.id)/cancel" -Headers $headers -Method Post
```

Cancellation, timeout, or orderly bridge shutdown stop the run's subprocess. Cancellation returns HTTP 202 and can be called again for an already terminal run.

HTTP 404 indicates an unknown profile or run ID, HTTP 429 indicates exhausted run capacity, and HTTP 400 indicates malformed or invalid arguments. Submissions are rejected while capacity is exhausted. When stateless profiles are absent, the collection routes return empty arrays and run-specific routes respond with HTTP 503.

## Troubleshooting and limitations

- An unavailable or closed stateful session is an error. The bridge never creates a replacement session.
- Check Claude Code's `/status` peer address and version if a session is not discovered. Desktop and CLI may use different named pipe namespaces. Discovery fails closed for unexpected addressing or process domain formats, including unverified macOS versions.
- Inspect the target's `crossSessionInbound` settings if a pipe write succeeds but the model does not see the message. CCD cannot present the normal terminal approval dialog for held messages; follow Claude Code's documented inbound controls.
- Events are bounded observations of the session. The audit log is a size-limited record, not a queryable message database.
- "callback address unavailable" at startup means another bridge is using the same state directory.
- On Linux and macOS the stable callback address has not been verified against a live Claude Code session.
- A real stateful test requires an active Claude session; a real stateless model response requires working Claude CLI authentication. Desktop authentication alone may not renew the standalone CLI login. Run `claude auth status` to check it, and renew the CLI login when necessary. Automated tests use local subprocesses and do not require a Claude account.

## MCP

`cc-bridge-mcp` is a Model Context Protocol server over stdio, built as a separate program:

```powershell
go build -o cc-bridge-mcp.exe ./cmd/cc-bridge-mcp
```

The MCP client starts it when needed and it calls the running bridge's HTTP API, so it adds no memory to the bridge and the token's scopes apply.

```json
{
  "mcpServers": {
    "cc-bridge": {
      "command": "C:\\path\\to\\cc-bridge-mcp.exe",
      "args": ["--url", "http://127.0.0.1:7432"],
      "env": { "CC_BRIDGE_TOKEN": "<this client's token>" }
    }
  }
}
```

Here `CC_BRIDGE_TOKEN` is the token of the client being configured. Tools: `list_sessions`, `get_session`, `send_message`, `get_reply` (optionally waits up to 50 seconds), `read_events`, `interrupt_session`, `list_profiles`, `start_run`, `list_runs`, `get_run`, `cancel_run`. Only numeric loopback addresses are accepted.

## Measure Windows resource use

From a separate PowerShell prompt, run this with the bridge's actual PID:

```powershell
.\scripts\measure-resources.ps1 -ProcessId 1234 -DurationSeconds 30
```

The script reports JSON with elapsed time, CPU usage in core-equivalent and machine-normalized percentages, lifetime peak working set, sampled peak private bytes, logical process I/O counters, and executable size. Process I/O can include pipes and other device traffic; it does not measure physical SSD writes. GPU engine utilization is sampled separately when the Windows performance provider is available. To compare idle and active runs, use separate bridge processes so the lifetime peak working set is scoped to each test.

To opt into the real Windows integration test and resource measurement, build
`dist/cc-bridge.exe` and run the following with Python 3.10 or newer. Select an
idle, disposable or explicitly authorized session: the test sends diagnostic
messages and interrupts one controlled diagnostic turn.

```powershell
go build -trimpath -ldflags "-s -w" -o dist/cc-bridge.exe ./cmd/cc-bridge
python scripts/validate-windows.py --session coordinator
```

The generated report is written to `dist/windows-validation.json` and ignored by Git.

To validate the stateless API with the installed Claude CLI, run:

```powershell
python scripts/validate-stateless-windows.py
```

The test submits two harmless, independent prompts (no tools), checks their separate session IDs and verifies that their conversation transcripts were not persisted. If the CLI login is expired or absent, `--expect-auth-error` checks the structured failure path instead. `--claude-executable` can select a trusted local test executable. Reports are written to `dist/stateless-validation.json` by default and ignored by Git.

## License

MIT. See [LICENSE](LICENSE).

### Windows validation: audit, scoped clients, and MCP

On Windows amd64, the source at `4e74d14` passed `go vet ./...`, all eight Go test packages, and both executable builds. A real cold-start/reuse check reached the same Orquestrador session, received a correlated reply, and completed an independent stateless Claude CLI call with no saved transcript. The measured bridge peak was 14.1 MiB in that run, excluding the Claude process.

In a separate matched comparison with 120 localhost read requests per process, the baseline (`42b133b`) peaked at 17.6 MiB and the candidate at 16.0 MiB (15.6 MiB after restart). These are observations for that workload, not worst-case memory bounds. The Windows smoke check also confirmed a stable callback identity after restart, a read-only token denied sending, and discovery of 11 tools over stdio MCP. Delayed reply correlation after restart is covered by the Go tests.
