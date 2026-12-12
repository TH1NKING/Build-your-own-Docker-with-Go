# Private Operator API v1

Run `agentctl migrate` against `AGENT_DATABASE_URL` before starting the Control Plane.
Add `--operator-listen=127.0.0.1:8080` to the TLS-enabled Control Plane command.
Omit it to run just the Worker API. The plain HTTP listener is loopback-only.
Use a protected tunnel for remote use. Keep this listener off the public reverse proxy.
There is one trusted Platform Operator and no accounts or access tokens on this listener.

All paths below use `http://127.0.0.1:8080/operator/v1`. Send JSON with
`Content-Type: application/json`. Unknown fields and invalid bodies return 400.
A missing Conversation returns 404. Times are RFC 3339 timestamps.

| Method and path | Body | Success |
| --- | --- | --- |
| POST /conversations | `{"title":"Analysis"}` (optional title, max 256 bytes) | 201 with id, title, created_at |
| GET /conversations | | 200 array, newest first |
| GET /conversations/{id} | | 200 Conversation |
| POST /conversations/{id}/messages | `{"content":"Calculate 3 + 4"}` (nonblank, max 32 KiB) | 201 Message with role `user` |
| GET /conversations/{id}/messages | | 200 array in submission order with id, conversation_id, role, content, created_at |

This slice stores Messages only. The asynchronous Agent Run slice will replace
the submission response with a Run identifier. To verify durable reads, set
`AGENT_TEST_DATABASE_URL` to a dedicated PostgreSQL test instance and run
`go test ./tests -run '^TestOperator' -count=1`. The test starts two successive
Control Plane processes against the same isolated database.
