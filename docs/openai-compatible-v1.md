# openai-compatible-v1

The Control Plane makes one Chat Completions request per adapter call.
Configure the provider's full base path (including `/v1`), model and credential at
startup. Only loopback endpoints may use HTTP or omit a credential. Redirects
are refused. Errors omit provider bodies, connection details and credentials.

- POST `{base}/chat/completions` with JSON `model`, `messages`, `stream`, and
  optional `tools`. The Model Credential travels only as a Bearer header.
  Messages have a role and string content. A function definition provides
  `name`, `description` and JSON Schema `parameters`. A complete assistant
  `tool_calls` entry has a unique id for pairing with a subsequent `tool`
  Message's `tool_call_id`, type `function`, a name and JSON object arguments
  encoded as a string. Tool name and argument policy belong to the Agent Loop.
  The loop rejects a reused call ID before enqueueing another Execution.
  Each Agent Run starts a new ID scope.
- Ordinary responses use `application/json`. Exactly one assistant choice
  completes with `finish_reason: stop` and nonblank text or `tool_calls` and
  one function call. A nil text callback requests this mode.
- A text callback requests `text/event-stream`. Each SSE event carries a JSON
  `data` payload. Concatenate choice zero's text, function name and argument
  fragments. The first tool delta supplies index zero, id and type, and
  subsequent tool deltas use index zero. One finish reason and a separate
  `data: [DONE]` event are required. An optional usage event after finish is
  ignored. Text callbacks are provisional and partial calls are never returned.
- Bounds are 4 MiB of response bytes, 1 MiB per stream line and 128 KiB each
  of assistant text and function arguments, including whitespace in the
  argument string. Truncated output (`length`),
  parallel choices or calls, malformed JSON and unsupported finishes fail.
  Reject duplicate object keys in both ordinary responses and individual
  SSE data objects, including nested objects, escaped keys and aliases
  differing only in case. A later value cannot replace an earlier Tool Call.
- The caller owns request deadlines and retry counts. Transport loss including
  premature stream EOF, timeouts and 5xx signal a retry. A 429 requires
  a valid `Retry-After`. For both 429 and 5xx, the next attempt waits for
  the longer of the local backoff and a valid provider delay (seconds or
  HTTP date). Cancellation during this wait prevents the next request.
  Other statuses and protocol failures are terminal. The adapter makes
  no retries on its own.

Run `go test ./tests -run '^TestModelAdapter' -count=1`. The test-only
`tests/modelsim` HTTP handler takes a scenario function of the received request.
It can delay a split response, omit the stream terminator, send malformed JSON
or return a chosen status and retry header. Fixtures also use hand-written wire
responses to check the adapter independently. No external service is contacted.
