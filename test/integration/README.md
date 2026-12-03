# Integration tests against the TypeScript mock

These tests run the Go client against the in-memory mock of the Sandbox API that ships with the TypeScript SDK ([`packages/vercel-sandbox-mock`](https://github.com/vercel/sandbox/tree/main/packages/vercel-sandbox-mock) in `vercel/sandbox`).

The unit tests in the module root check the client against a fake written alongside it, so both share one reading of the protocol. The mock is a second implementation, written by the SDK's own authors: it serves the HTTP API from memory and runs commands in an emulated shell ([just-bash](https://github.com/vercel-labs/just-bash)). Passing here means the two readings agree.

They are opt-in. Without `SANDBOX_MOCK_DIR` every test is skipped, so `go test ./...` stays offline and needs nothing but Go.

## Requirements

- [bun](https://bun.sh) on `PATH`. It runs the mock's TypeScript directly, with no build step.
- A checkout of [`vercel/sandbox`](https://github.com/vercel/sandbox). Nothing is installed or built inside it.

## Running

```sh
# once: install the bridge's two dependencies (downloads from npm)
(cd test/integration/mockbridge && bun install)

# from the module root
SANDBOX_MOCK_DIR=/path/to/sandbox/packages/vercel-sandbox-mock go test -count=1 -v ./test/integration/
```

`-count=1` stops Go from serving a cached result when only the mock has changed.

## How it works

The mock is a `fetch` replacement for the TypeScript SDK, not a server. [`mockbridge/bridge.ts`](mockbridge/bridge.ts) wraps it in one: it imports `MockServer` from `$SANDBOX_MOCK_DIR/src/server/mock-server.ts`, listens on a free local port, hands each request to the mock's `fetch` and returns its response.

The first test that needs it starts `bun bridge.ts` and reads the port from its output; `TestMain` stops it at the end. The mock's sources import `just-bash` and `tar-stream`, which are found through `NODE_PATH` pointing at `mockbridge/node_modules`. The versions are pinned in `mockbridge/package.json` to match the TypeScript repo's lockfile.

All tests share one mock instance, so each uses its own sandbox names.

## What is covered

Creating sandboxes and reading their metadata, running and starting commands, log streaming, stdin (piped, written in pieces, and a multi-chunk write), kill, file upload and download including binary and streamed files, the `FS()` helper, stop and automatic resume, snapshots and restore, fork, list, get, get-or-create, update, delete, session timeout and network policy updates, users and groups, and the errors for things that do not exist.

## What the mock cannot check

The mock emulates what the TypeScript SDK needs, which leaves gaps. These are covered by the unit tests only:

| Area | Limit of the mock |
|---|---|
| `FS().ReadDir` | **Skipped.** The mock answers `find -printf` with `name\|type` whatever format is requested, because that is the one format the TypeScript SDK sends. The Go SDK also asks for size, permissions and modification time, so that each entry can answer `Info()` without a second command. GNU `find` in a real sandbox supports this; the mock does not. |
| Pagination | The mock never returns a cursor, so walking pages is not exercised. `Limit` is. |
| Retries, rate limits, dropped streams | The mock never fails, so none of the recovery paths run. |
| Network policy read-back | A custom policy is reported as a bare `{"mode":"custom"}`, so the allowed domains cannot be compared. |
| User identity | Users and groups are tracked, but every command runs as one identity. `whoami`, file ownership and permissions between users cannot be checked. |
| Relative `Cwd` for commands | The mock does not resolve it against the working directory (`pwd` printed the relative path as given), so the test passes an absolute path. |
| Per-command `Env` under `sh -c` | Not visible to a nested shell in the emulator. The test reads it with `printenv`. |
| Time | Nothing expires or times out. |

A pass here is evidence that requests and responses are shaped correctly. It is not a substitute for a run against the real API; see [`examples`](../../examples/README.md) for programs that do that.

## These tests may be thrown away

They depend on the internals of another repository (`src/server/mock-server.ts` and the shape of `MockServer`), not on a published interface. If the mock moves or changes, fix the import in `bridge.ts` or delete this directory; nothing else in the module depends on it.
