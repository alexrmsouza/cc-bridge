# CC Bridge

CC Bridge is a lightweight, local HTTP bridge for already-running Claude Code sessions. It connects directly to the session's cross-session messaging inbox. Keep working in Claude Code Desktop (CCD) while an authenticated local client sends instructions to the same session.

No additional Claude process, runtime, container, database, or network service is required. Claude Code itself must already be running.

## Requirements

- Windows with Claude Code cross-session messaging enabled (Claude Code v2.1.234 or newer), or Linux/macOS (v2.1.224 or newer). Native Windows is the platform validated with CCD so far. Linux and macOS builds are experimental until live session interoperability is verified.
- Go, as specified in `go.mod`, when building from source.
- A named Claude Code session with a reachable inbox and inbound messaging permitted by its settings.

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
| `--allow` | Required comma-separated permitted session names or IDs. `*` explicitly permits every discovered session. |
| `--config` | Optional path to a TOML configuration file. Explicit flags override file settings. |
| `--config-dir` | Claude Code configuration directory, if different from the normal default. |
| `--token` | API bearer token, at least 16 bytes. Prefer the `CC_BRIDGE_TOKEN` environment variable to keep it out of process arguments. |

Example configuration (`bridge.toml`):

```toml
[server]
host = "127.0.0.1"
port = 7432

[sessions]
allow = ["coordinator"]
```

Run `cc-bridge --config bridge.toml` with `CC_BRIDGE_TOKEN` set.

The listener is restricted to localhost. Keep the token private and do not expose the bridge to a network or configure a public tunnel. Messages can ask the receiving Claude to perform work under its existing permissions.

## HTTP API

Use `Authorization: Bearer <token>` on API requests. Supply a session's exact ID returned by `/sessions` in subsequent requests. Session selection is constrained by the configured allowlist.

| Method and route | Operation |
| --- | --- |
| `GET /health` | Service health. |
| `GET /sessions` | Discover allowed, active sessions. |
| `GET /sessions/{id}` | Inspect an allowed session. |
| `POST /sessions/{id}/messages` | Send an instruction. |
| `GET /sessions/{id}/messages` | Read bounded transcript and callback events. Use `after` to continue incrementally. |
| `GET /sessions/{id}/events` | Subscribe to server-sent events (SSE). |
| `POST /sessions/{id}/interrupt` | Ask a busy or waiting session to stop its current work. |

### Example

```powershell
$base = 'http://127.0.0.1:7432'
$headers = @{ Authorization = "Bearer $env:CC_BRIDGE_TOKEN" }
Invoke-RestMethod "$base/sessions" -Headers $headers

# Copy the exact session ID returned above.
$id = '<session-id>'
$body = @{ message = 'Report your current status.'; message_id = [guid]::NewGuid().ToString() } | ConvertTo-Json
Invoke-RestMethod "$base/sessions/$id/messages" -Headers $headers -Method Post -ContentType 'application/json' -Body $body
Invoke-RestMethod "$base/sessions/$id/messages" -Headers $headers
curl.exe -N -H "Authorization: Bearer $env:CC_BRIDGE_TOKEN" "$base/sessions/$id/events"
```

Provide an optional `message_id` for idempotent retries while the ID remains in the bounded in-memory cache (up to 128 recent submissions per session). Always check the returned delivery status and subsequent events before deciding whether to retry.

## Delivery and replies

The bridge discovers the IPC address from Claude Code session metadata and writes a peer message into that session's authenticated named pipe. Successfully writing to the pipe establishes transport acceptance only. Claude Code can hold, refuse, or deliver the message later, depending on the session's inbound policy and current work. The model may process a delivered message between tool calls or begin a new turn if idle.

For replies, Claude Code can choose to call its native `SendMessage` tool with the bridge's callback address. This is not automatic. The bridge attributes callback events to the originating endpoint and reads transcript changes incrementally from the end of the file at first observation. It retains up to 128 events per observed session, with up to 32 observed sessions in memory. Older observations are evicted. A callback or transcript event is evidence of activity. A transcript peer message matching the submission ID is marked `delivered`. To explicitly correlate a native reply, include the request ID in your instruction and ask Claude to begin its SendMessage reply with `cc-bridge-reply:<message_id>` followed by a newline and the answer. The bridge marks a matching reply from the target as `processed` and returns `reply_to`. This means Claude responded to the request; it does not attest completion of external work. Uncorrelated native replies are marked `received`.

`/interrupt` sends a high-priority instruction asking the model to stop. This is cooperative and can start another turn if the session becomes idle before it arrives. The native peer inbox exposes no documented hard-cancellation operation. Use the stop button in Claude Code Desktop when immediate cancellation is required.

## Troubleshooting and limitations

- An unavailable or closed session is an error. The bridge never creates a replacement session.
- Check Claude Code's `/status` peer address and version if a session is not discovered. Desktop and CLI may use different named pipe namespaces. Discovery fails closed for unexpected addressing or process domain formats, including unverified macOS versions.
- Inspect the target's `crossSessionInbound` settings if a pipe write succeeds but the model does not see the message. CCD cannot present the normal terminal approval dialog for held messages; follow Claude Code's documented inbound controls.
- Transcript and callback events are bounded observations of the session; the bridge does not maintain a durable database of messages.
- On Windows, testing requires a real authenticated Claude session for end-to-end validation. Automated tests cover the bridge contract with local tests and do not require a Claude account.

This is an HTTP API. Integrating Dot or exposing MCP tools is future work; access to a local HTTP listener depends on the client runtime.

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

## License

MIT. See [LICENSE](LICENSE).
