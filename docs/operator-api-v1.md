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

The Message and Run commit together. A concurrent submission to the same
Conversation returns 409 with `conversation_busy` and writes nothing.
A pending Run advances to `model`, then `succeeded` with a complete assistant
Message or `failed` with a reason. Each model attempt has a 90 s deadline.
A Control Plane that restarts during the request can retry after 95 s. The
attempt is already charged. The cap is three attempts per decision, twelve
per Run. A committed decision never needs a second request.

SSE data is JSON with type, run_id, state and at. For `delta` events render
`text` provisionally. Reset it on `model_started` and `model_retry`.
On `finished`, read Messages again and close the stream. To reconnect, send
`Last-Event-ID` or `?after=N` with the last processed ID. The header takes
precedence. Cursors are exclusive and may have gaps.

To verify durable reads, set `AGENT_TEST_DATABASE_URL` to a dedicated test
PostgreSQL instance and run `go test ./tests -run '^TestOperator' -count=1`.
The suite restarts the actual CLI and simulates only the Model Provider.
