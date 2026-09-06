# HS OJ Judge Worker

Dependency-light Go worker for compiling and running untrusted online-judge submissions.
The worker is organized around replaceable interfaces so production deployments can plug
in Redis Streams, MinIO/S3, and an isolate/nsjail/container backend without changing the
orchestration logic.

## Packages

- `internal/stream`: job messages, protocol parsing, and an in-memory stream for tests.
- `internal/job`: validated job model and problem types.
- `internal/compiler`: language commands and compile lifecycle.
- `internal/sandbox`: backend-neutral command/limits abstraction and local runner.
- `internal/scheduler`: synchronized CPU allocator (never leases a CPU twice).
- `internal/checker`: exact, token, and special-judge checkers.
- `internal/runtime`: compile → execute tests → check → cleanup orchestration.
- `internal/storage`: artifact and idempotency interfaces with local memory/file adapters.
- `internal/observability`: small logging and metrics interfaces.

The wire format is documented by `api/judge-protocol.schema.json`. A job can be sent
directly as JSON or inside an envelope with a `job` field.

## Running

```sh
go test ./...
go vet ./...
go build ./cmd/judge-worker
```

`JUDGE_CPUS=0,1` restricts CPU leases and `JUDGE_WORK_DIR=.judge-work` selects the
compile workspace. The default executable uses the in-memory stream and is intended as
a local integration entry point; implement `stream.Consumer` and `storage.ArtifactStore`
adapters for a deployed queue/storage service.

Production sandbox implementations should enforce memory, process, filesystem, network,
and CPU limits. The local runner is deliberately only a development backend.
