# vercel-sandbox-go Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A Go SDK for Vercel Sandbox, ported from the TypeScript `@vercel/sandbox` 5.1.0.

**Architecture:** One package, `sandbox`, at the module root. An unexported transport (`transport.go`, `retry.go`, `ndjson.go`) does HTTP, retry and stream decoding; an unexported `api` layer has one method per endpoint and returns wire structs; exported handles (`Client`, `Sandbox`, `Session`, `Command`, `Snapshot`, `FileSystem`, `User`) wrap it. The design allowed folding `internal/apiclient` into the package; this plan does that, since nothing else imports it.

**Tech Stack:** Go 1.24+, standard library only. Tests use `net/http/httptest`.

**Spec:** `docs/superpowers/specs/2026-12-03-vercel-sandbox-go-design.md`. Wire reference: `../sandbox/packages/vercel-sandbox/src/`.

**Execution:** the requester said "approved, build it"; executed natively in the authoring session. No `git init`, no commits (spec, Build notes), so tasks have no commit step.

## Global Constraints

- Module `github.com/philipmuir/vercel-sandbox-go`; `package sandbox`; `go 1.24` in `go.mod`.
- No third-party modules. No `log` or `log/slog` import. Nothing written to stdout or stderr.
- No channels in exported signatures.
- No exported name starts with `Sandbox` except `Sandbox`.
- `context.Context` is the first parameter of every method that does I/O.
- Base URL `https://api.vercel.com`; `teamId` query parameter on every request; user agent `vercel-sandbox-go/<version> (Go/<runtime.Version()>; <GOOS>/<GOARCH>)`.
- Retry: 2 retries, 400ms base, factor 2, jitter; on network error, 429, 5xx; `Retry-After` above 20s returns at once.
- Durations are `time.Duration` in Go, milliseconds on the wire. Timestamps are `time.Time`, epoch milliseconds on the wire.
- Where this plan and the TypeScript source disagree on wire details, the TypeScript source wins.
- Every task ends with `go vet ./... && go test -race ./...` passing.

## Review Focus

1. A caller cancels the context while a command's log stream is open: the call returns `context.Canceled` promptly and the HTTP body is closed. Test in Task 5.
2. A caller `break`s out of `Command.Logs` early: the stream is closed and no goroutine is left running. Test in Task 5.
3. The API adds a status, stop reason or field the SDK has not seen: decoding succeeds and the unknown string passes through. Test in Task 3.
4. `WriteFiles` is given a path with `..` or an absolute path outside the working directory: the tar entry name is the normalised relative path, as TypeScript `normalizePath` produces. Test in Task 6.
5. Two goroutines hit a stopped persistent sandbox at once: one resume request is sent, both calls succeed. Test in Task 7.

---

## File map

| File | Responsibility |
|---|---|
| `go.mod`, `LICENSE`, `NOTICE`, `README.md` | module metadata and docs |
| `version.go` | `Version` constant |
| `errors.go` | `APIError`, `StreamError`, sentinels |
| `credentials.go` | `Credentials`, env and OIDC resolution, refresh |
| `transport.go` | request building, auth, user agent, JSON decode into `APIError` |
| `retry.go` | retry policy |
| `ndjson.go` | line-delimited JSON reader that distinguishes clean end from truncation |
| `wire.go` | unexported structs matching `validators.ts` |
| `api.go` | one unexported method per endpoint |
| `types.go` | exported enums, `Info`, `SessionInfo`, `Route`, pages, `Ptr` |
| `networkpolicy.go` | `NetworkPolicy`, API conversion, validation, `ParseNetworkPolicy` |
| `client.go` | `Client`, `ClientOptions`, `NewClient`, package-level wrappers |
| `sandbox.go` | `Sandbox` handle, create/get/list/fork/update/delete, auto-resume |
| `session.go` | `Session` handle and `ExecutionContext` |
| `command.go` | `Command`, `CommandFinished`, logs, stdin |
| `files.go` | `File`, tar writer, path normalisation, read and download |
| `filesystem.go` | `FileSystem` |
| `user.go` | `User`, groups, name validation |
| `snapshot.go` | `Snapshot`, list, tree |
| `fake_test.go` | shared `httptest` fake of the API |
| `examples/basics/main.go` | runnable example |

## Tasks

Each task: write the tests named, see them fail, implement, see them pass, run vet and race.

### Task 1: Module, errors, transport, retry

**Files:** `go.mod`, `version.go`, `errors.go`, `transport.go`, `retry.go`, `transport_test.go`

**Produces:**
- `type APIError struct{ StatusCode int; Message string; Body []byte; SandboxName, SessionID string; Header http.Header }`; `Error()`; `Is(fs.ErrNotExist)` true for 404.
- `type StreamError struct{ Code, Message, SessionID string }`.
- `type transport struct`; `func (t *transport) do(ctx, reqSpec) (*http.Response, error)`; `func decode[T any](resp *http.Response) (T, error)`.
- `reqSpec{ method, path string; query url.Values; body any; rawBody io.Reader; headers http.Header; noRetry bool }`.

**Tests:** 5xx retried twice then returned as `APIError`; 429 with `Retry-After: 1` waits then retries; `Retry-After: 30` returns at once; 4xx not retried; context cancelled during backoff returns `context.Canceled`; `teamId`, user agent and bearer header present; error message is `Status code 404 is not ok: <server message>`; session ID and sandbox name extracted from the URL as `base-client.ts` does.

### Task 2: Credentials

**Files:** `credentials.go`, `credentials_test.go`

**Produces:** `type Credentials struct{ Token, TeamID, ProjectID string }`; `ErrNoCredentials`; `resolveCredentials(opts ClientOptions, getenv func(string) string) (Credentials, error)`; `tokenSource` with `token(ctx) string` that re-reads `VERCEL_OIDC_TOKEN` when the JWT is within 5 minutes of `exp`.

**Tests:** explicit wins; partial explicit errors naming missing fields; OIDC JWT decoded to team and project; `VERCEL_TOKEN` + `VERCEL_ORG_ID`/`VERCEL_TEAM_ID` + `VERCEL_PROJECT_ID`; none gives `ErrNoCredentials`; token optional with `AuthHeaders`; refresh swaps the token when the env value changed.

### Task 3: Wire structs, public types, network policy

**Files:** `wire.go`, `types.go`, `networkpolicy.go`, `types_test.go`, `networkpolicy_test.go`

**Produces:** `Status`, `StopReason`, `Region`, `Architecture`, `Persistence`; `Info`, `SessionInfo`, `Route`, `SnapshotInfo`; `Ptr[T]`; `NetworkPolicy` with `AllowAll()`, `DenyAll()` constructors and struct form; `toAPI`/`fromAPI`; `(NetworkPolicy).Validate() error`; `ParseNetworkPolicy(string) (NetworkPolicy, error)`.

**Tests:** unknown status string round-trips (Review Focus 3); epoch ms to `time.Time`; mount mode `read-only` reads as `snapshot`, absent as `read-write`; policy round trip for allow-all, deny-all, domain list, rules map, legacy `custom` response; rule validation rejects two actions, body on 204, proxy-managed headers.

### Task 4: Client and sandbox lifecycle

**Files:** `api.go`, `client.go`, `sandbox.go`, `fake_test.go`, `sandbox_test.go`

**Produces:** `NewClient(ClientOptions) (*Client, error)`; `(*Client).Create/Get/GetOrCreate/Fork/List`; package-level wrappers; `CreateParams`, `GetParams`, `ForkParams`, `ListParams`, `UpdateParams`, `StopParams`, `StopResult`; `(*Sandbox).Info/Name/Session/Domain/Stop/Update/ExtendTimeout/UpdateNetworkPolicy/Delete/ListSessions/ListSnapshots/Snapshot`; `Page[T]` with `Next` cursor and `All` iterators.

**Tests:** create sends every field with durations in ms on `POST /v3/sandboxes`; get by name with resume flag; get-or-create falls back to create on 404; fork path and body; list filter by single tag, multiple tags rejected; pagination iterator walks cursors; update sends only set fields; stop returns session and snapshot; domain lookup by port, error for unknown port.

### Task 5: Sessions and commands

**Files:** `ndjson.go`, `session.go`, `command.go`, `command_test.go`

**Produces:** `ExecutionContext` interface; `RunCommandParams` (with `OnStart`); `(*Session).RunCommand/StartCommand/GetCommand`; `Command` with `Logs`, `Wait`, `Output`, `Stdout`, `Stderr`, `Kill`, `WriteStdin`, `CloseStdin`; `CommandFinished`; `LogLine`; `OutputStream`.

**Tests:** blocking run streams to `Stdout`/`Stderr` writers and returns exit code; `OnStart` called before output; stream truncated mid-run falls back to logs (skipping delivered bytes) then `wait`; `Logs` reconnects after a dropped body and does not repeat bytes; `stream: "error"` record becomes `*StreamError`; context cancel mid-stream (Review Focus 1); early `break` closes the body (Review Focus 2); `Stdin` reader piped and closed; stdin offset advances; kill sends the signal; non-zero exit is not an error.

### Task 6: Files

**Files:** `files.go`, `files_test.go`

**Produces:** `File{ Path string; Content []byte; Reader io.Reader; Size int64; Mode fs.FileMode }`; `WriteFiles`, `MkDir`, `ReadFile`, `ReadFileBytes`, `DownloadFile` on `Session` and `Sandbox`; `normalizePath(filePath, cwd, extractDir string) (string, error)`.

**Tests:** handler gunzips and untars the upload and sees names, contents and modes; `normalizePath` table from `normalizePath.test.ts` (Review Focus 4); read 404 gives `fs.ErrNotExist`; download writes the file and creates parent directories when asked.

### Task 7: Auto-resume

**Files:** `sandbox.go`, `resume_test.go`

**Tests:** call on a stopped session triggers one resume and one retry; second failure is returned, not retried; two concurrent callers share one resume (Review Focus 5); non-persistent sandbox does not resume; a started command is not replayed.

### Task 8: FileSystem

**Files:** `filesystem.go`, `filesystem_test.go`

**Produces:** the method list in the spec. Tests assert the command and arguments each method runs, parse of `stat` and `readdir` output, and the error mapping for missing files.

### Task 9: Users and groups

**Files:** `user.go`, `user_test.go`

**Produces:** `User`, `UserInfo`, `CreateUserParams`, `ErrUserAlreadyExists`; `(*Sandbox).DefaultUser/CreateUser/AsUser/CreateGroup/AddUserToGroup/RemoveUserFromGroup`.

**Tests:** name validation table; command wrapping with `sudo -u`; duplicate user maps to `ErrUserAlreadyExists`; files written as a user are chowned.

### Task 10: Snapshots

**Files:** `snapshot.go`, `snapshot_test.go`

**Produces:** `(*Client).GetSnapshot/ListSnapshots/SnapshotTree`; `(*Snapshot).Delete`; package-level wrappers.

### Task 11: Docs and example

**Files:** `README.md`, `LICENSE`, `NOTICE`, `examples/basics/main.go`

README: install, the import line and its aliased form, credentials, one example per area, the channel adapter, the `slog` transport, what is not included. Final check: `gofmt -l .` empty, `go vet ./...`, `go test -race ./...`, `go build ./examples/...`.
