# Private Operator API v1

Run `agentctl migrate` against `AGENT_DATABASE_URL` before starting the Control Plane.
Add `--operator-listen=127.0.0.1:8080` to the TLS-enabled Control Plane command.
Set `AGENT_MODEL_BASE_URL` (including `/v1`), `AGENT_MODEL_NAME` and
`AGENT_MODEL_CREDENTIAL` for the [model adapter](openai-compatible-v1.md).
Only a loopback provider can omit its credential. Omit the listener flag to run just the Worker API. The plain HTTP listener is loopback-only.
Use a protected tunnel for remote use. Keep this listener off the public reverse proxy.
There is one trusted Platform Operator and no accounts or access tokens on this listener.
Open `http://127.0.0.1:8080/` for the embedded Console. A Conversation link
keeps its ID in the URL fragment. On refresh, the Console reloads the Run and
Message history and resumes the active timeline from its session cursor.
Select an earlier Run's execution record to replay its events.

All paths below use `http://127.0.0.1:8080/operator/v1`. Send JSON with
`Content-Type: application/json`. Unknown fields and invalid bodies return 400.
A missing Conversation returns 404. Times are RFC 3339 timestamps.
An existing Conversation without Runs returns `[]` from its Run list.
Cancellation requires exactly one empty JSON object. Empty input, `null`,
extra fields or trailing values return 400 before any state change.

| Method and path | Body | Success |
| --- | --- | --- |
| POST /conversations | `{"title":"Analysis"}` (optional title, max 256 bytes) | 201 with id, title, created_at |
| GET /conversations | | 200 array, newest first |
| GET /conversations/{id} | | 200 Conversation |
| POST /conversations/{id}/messages | `{"content":"Calculate 3 + 4"}` (nonblank, max 32 KiB) | 202 Run with id and input_id |
| GET /conversations/{id}/messages | | 200 array in submission order with id, conversation_id, role, content, created_at |
| GET /conversations/{id}/runs | | 200 array in submission order |
| GET /runs/{id} | | 200 Run with current state, attempts, optional reason and answer_id |
| GET /runs/{id}/events | | 200 SSE ordered by increasing event id |
| POST /runs/{id}/cancel | `{}` | 200 Run with the committed terminal state |

The Message and Run commit together. A concurrent submission to the same
Conversation returns 409 with `conversation_busy` and writes nothing.
A Run starts `pending` and advances to `model`. A valid Tool Call puts the
Run in `waiting` until the Worker claims it. `executing` and `recovering`
distinguish normal processing from a missed heartbeat. Once a result is
available the next model decision receives the paired call and tool response.
Successful completion (`succeeded`) publishes the assistant Message.
`failed` carries a reason such as `worker_lost`, `tool_call_limit`,
`execution_time_limit`, `model_attempt_limit` or `invalid_tool_call`.
Cancellation ends a nonterminal Run as `cancelled` and withdraws unclaimed
work. Repeating cancellation returns the existing outcome. The Worker keeps
its capacity occupied until local cleanup succeeds.

The only tool, `execute_python`, takes `source` (32 KiB), optional `stdin`
(8 KiB), `output_paths` (up to 16 distinct clean relative paths), and
`attachment_ids` (up to 16 distinct opaque IDs). Nonempty attachment input
fails as `attachments_unavailable` until Conversation authorization and
staging land. Each Run permits eight calls. Read `tool_calls`, `execution_ns`
and `budget_ns` for progress. The last two are nanoseconds. The default
`--run-execution-budget=10m` applies to newly admitted Runs.

A reserved Sandbox remains subject to its recovery deadline during model
requests. When the Worker goes into recovery, a complete model response
can be held privately (`decision_held`). The original Worker must restore
the same live Sandbox before the decision is published or dispatched.
The `recovered` event marks this transition. The decision survives a
Control Plane restart without another model request. Cancellation discards
it. Once the recovery deadline passes, the outcome is `worker_lost`, even
between background sweeps. An already acknowledged result and its charge
remain in the timeline regardless of the later outcome.

The final authority check uses the database clock after the potentially
blocking Message, Step and event writes. A savepoint lets the Control Plane
withdraw those writes while retaining the Run and reservation locks.
Within the recovery window it holds a complete decision for the original
Worker. After the window, even a pending cancellation yields `worker_lost`.

Each model attempt has a 90 s deadline.
A Control Plane that restarts during the request can retry after 95 s. The
attempt is already charged. The cap is three attempts per decision, twelve
per Run. A committed decision never needs a second request.

SSE data is JSON with type, run_id, state and at. Events `tool_call`,
`waiting`, `executing`, `recovering` and `result` identify the Execution.
The `tool_call` text is Python source. The `result` text is JSON containing
status, up to 4096 bytes per output stream ending at a UTF-8 character boundary,
truncation flags, resource usage
and any declared file metadata. The complete bounded result stays in
PostgreSQL. Render `delta` text provisionally. Reset it on disconnect,
`model_started` and `model_retry`. A progress cursor stores only the attempt
and byte range. The text comes from the in-flight stream or, on successful
replay, the committed assistant Message for that attempt. If neither exists,
`model_progress` advances the cursor without text. Clients should never
store previews in session history. Older stored deltas are redacted on read.
On `finished`, read Messages again and close the stream. To reconnect, send
`Last-Event-ID` or `?after=N` with the last processed ID. The header takes
precedence. Cursors are exclusive and may have gaps.

To verify durable reads, set `AGENT_TEST_DATABASE_URL` to a dedicated test
PostgreSQL instance and run `go test ./tests -run '^TestOperator' -count=1`.
The suite restarts the actual CLI and simulates only the Model Provider.
