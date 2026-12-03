# vercel-sandbox for Go: design

Date: 2026-12-03
Status: awaiting approval

## Intent

A Go SDK for Vercel Sandbox, so Go programs can create sandboxes, run commands in them, move files in and out, and snapshot them, the same way the TypeScript and Python SDKs allow.

The why has not been stated by the requester. The design assumes the goal is a faithful Go counterpart to the two existing SDKs, not a new API of its own.

## Reference material

Both live next to this repo and are the source of truth for wire behaviour:

- TypeScript `@vercel/sandbox` 5.1.0: `../sandbox/packages/vercel-sandbox/src/`. This is the primary reference. Key files: `api-client/api-client.ts` (every endpoint), `api-client/validators.ts` (response shapes), `api-client/with-retry.ts`, `sandbox.ts`, `session.ts`, `command.ts`, `filesystem.ts`, `sandbox-user.ts`, `snapshot.ts`, `network-policy.ts`, `utils/get-credentials.ts`.
- Python `vercel-sandbox`: `../vercel-py/src/vercel-sandbox/`. Secondary; consult where TypeScript behaviour is unclear.

Where this document and the TypeScript source disagree on wire details (paths, field names, retry rules), the TypeScript source wins.

## Naming and layout

Stated by the requester on 2026-12-03: the module is `github.com/philipmuir/vercel-sandbox-go`.

- Module path and import path: `github.com/philipmuir/vercel-sandbox-go`. The package sits at the module root, so the two are the same.
- Local directory: `/Users/phil/code/agents/vercel/vercel-sandbox-go` (my call, renamed from `sandbox-go` to match).
- Package clause: `package sandbox` (stated by the requester on 2026-12-03). Callers write `sandbox.NewClient(...)` and can alias the import if the name collides with one of their own.
- This is a personal port, not a Vercel release. The user agent is `vercel-sandbox-go/<version>`, not `vercel/sandbox/...`, so it does not present itself to the API as the first-party SDK.
- Licence: Apache-2.0, since the code is ported from the Apache-2.0 TypeScript SDK, with a `NOTICE` crediting the original. Copyright line names the requester.

```
vercel-sandbox-go/
  go.mod                   module github.com/philipmuir/vercel-sandbox-go
  README.md
  LICENSE, NOTICE
  *.go                     package sandbox: the whole public API
  internal/apiclient/      HTTP transport, retry, ndjson, tar writer
  examples/basics/         runnable example, needs live credentials
```

## Goals

- Cover the Sandbox REST API as the TypeScript SDK does: sandboxes, sessions, commands, files, snapshots, network policy, users and groups.
- Idiomatic Go: `context.Context` first on every call that does I/O, option structs, `error` returns, `io.Reader`/`io.Writer` for streams, `iter.Seq2` for pagination and log streaming.
- Standard library only. No third-party modules.
- Tested without network access, against `net/http/httptest`.
- Go 1.24 minimum in `go.mod` (the machine has 1.27.4).

## Non-goals (first cut)

- Interactive browser login for local development (`auth/oauth.ts`, `dev-credentials.ts`), and reading the Vercel CLI's linked-project files.
- `defineSandboxProxy` (`proxy.ts`).
- The drives client (`@vercel/drives`). Mounts on create/update are still supported as plain data, since they are fields on the sandbox API.
- A mock server package (`vercel-sandbox-mock`).
- Serialization for workflow runtimes (`SerializedSandbox` and friends).
- A PTY client for interactive sessions. `OpenInteractive` returns the URL and token the API gives back; connecting to it is the caller's job.
- A CLI.
- Publishing, CI, release tooling.

## Anti-goals

- Wire behaviour that differs from the TypeScript SDK (different retry rules, different field names), since the two would then disagree against the same API.
- A Go API that is a transliteration of TypeScript: overload-style variadics, `Promise`-like wrappers, getters for every field.

## Approaches

1. **Hand-written port of the TypeScript SDK, single package, standard library only.** Chosen. The API has no published OpenAPI document in either repo, the surface is about 30 endpoints, and several behaviours (ndjson log streaming with reconnect, stdin offsets, tar upload) are not expressible in a generated client anyway.
2. **Thin generated-style REST client plus a separate high-level package.** Two layers to keep in sync, and with no schema to generate from the low layer is hand-written regardless. Rejected.
3. **Wrap the `sandbox` CLI or the Node SDK from Go.** Needs Node at runtime and loses streaming and typed errors. Rejected.

The requester did not weigh in on these; the choice is mine.

## Go patterns the package follows

Added 2026-12-03 after the requester asked which idioms apply and whether a channel-based version should exist. Where this section and a signature sketch below disagree, this section wins.

1. **An explicit `Client`, no hidden global state.** `client, err := sandbox.NewClient(opts)`; then `client.Create(ctx, params)`, `client.Get`, `client.List`, `client.Fork`, `client.GetSnapshot` and so on. Construction does no I/O. Package-level `Create`, `Get`, ... remain as thin wrappers over a lazily built default client that reads the environment, the way `http.Get` wraps `http.DefaultClient`. Params structs therefore do not embed `ClientOptions`. Source: Python's `SandboxClient` ("construction performs no I/O"); TypeScript instead repeats credentials on every call.
2. **`context.Context` is the first argument of everything that does I/O** and is the only cancellation and deadline mechanism. It replaces TypeScript's `signal` and Python's cancellation scopes. A context bounds the whole operation including retries; `ClientOptions.RequestTimeout` is the separate per-attempt limit for ordinary requests (Python makes the same split). Streams and waits have no per-attempt limit.
3. **Commands look like `os/exec`.** `Stdout`/`Stderr` are `io.Writer`, `Stdin` is `io.Reader`, plus `Output`, `Stdout`, `Stderr` helpers on the handle. One deliberate difference from `os/exec`: a non-zero exit is not an error, matching both existing SDKs.
4. **Streams are `io.Reader`/`io.Writer`; sequences are `iter.Seq2[T, error]`.** No channels in the public API (see next section).
5. **Params structs, not functional options.** Create has about 25 fields; a struct literal is clearer and the zero value means "omit". Where the API distinguishes "unset" from "set to empty/false" (`Update`, which like Python sends only caller-supplied fields), fields are pointers, with a small generic `Ptr[T]` helper.
6. **Errors are values.** Typed `*APIError` and `*StreamError` for `errors.As`; sentinels (`ErrNoCredentials`, `ErrUserAlreadyExists`) for `errors.Is`; 404s match `fs.ErrNotExist`; context errors pass through unwrapped so `errors.Is(err, context.Canceled)` works. No panics for runtime conditions.
7. **Open string enums.** `Status`, `StopReason`, `Region`, `Architecture` are named string types with constants. Unknown values from the API pass through unchanged (both SDKs do this for stop reasons and regions).
8. **Handles are safe for concurrent use.** `Sandbox`, `Session`, `Command`, `Client`. Metadata behind a mutex; one shared in-flight resume; a started command is never replayed by auto-resume (Python's `can_replay` rule).
9. **No goroutine outlives the call that started it** unless the caller holds something to stop it (a context or a `Close`). Uploads use `io.Pipe` with one goroutine that ends when the request ends.
10. **Cleanup is `defer`.** `defer sb.Stop(context.WithoutCancel(ctx), ...)` in examples, in place of Python's context managers and TypeScript's `Symbol.dispose`. Anything returning an `io.ReadCloser` must be closed by the caller.
11. **Naming.** No `Get` prefix on accessors; names follow `os` and `os/exec` where an equivalent exists (`ReadDir`, `MkdirTemp`, `RemoveAll`); small consumer-side interfaces (`ExecutionContext`); accept interfaces, return concrete types.
12. **`RunCommandParams.OnStart func(*Command)`**, called once the command record arrives and before output is routed. Both SDKs have it; it is how a caller learns the command ID of a blocking run.

## Channels: not in the public API

Considered and rejected for the three places they could appear:

- **Log lines.** A `<-chan LogLine` needs a goroutine that blocks on send. A consumer that stops reading leaks it unless they also cancel a context, and the terminal error needs a second channel or an `Err()` method checked after the loop. `iter.Seq2[LogLine, error]` runs on the caller's goroutine, carries the error in-band, and `break` closes the HTTP stream. That is the behaviour TypeScript gets from its async generator plus `Symbol.dispose`, and Python from its `ByteReader`.
- **Command completion.** A `Done() <-chan struct{}` would force a background goroutine per started command polling `wait`. `Wait(ctx)` blocks instead; a caller who wants to `select` wraps it in one goroutine of their own.
- **Pagination.** Same argument as logs.

A caller who wants a channel gets one in a few lines, and owns the goroutine:

```go
ch := make(chan sandbox.LogLine)
go func() {
    defer close(ch)
    for line, err := range cmd.Logs(ctx) {
        if err != nil { return }
        select { case ch <- line: case <-ctx.Done(): return }
    }
}()
```

The README shows this. Channels and goroutines are used internally where they fit (shared resume, upload pipe).

## Type names

The package is `sandbox`, so exported names drop a leading `Sandbox`: callers already read the package name at every use.

- `sandbox.Sandbox` stays. A package's primary type sharing its name is established Go (`time.Time`, `context.Context`, `url.URL`, `regexp.Regexp`, `list.List`); the stutter rule that linters enforce is about prefixes, as in `sandbox.SandboxUser`.
- `SandboxUser` becomes `User`; `SandboxInfo` becomes `Info`; `SandboxPage` becomes `Page`. The small record `DefaultUser` returns is `UserInfo`.
- `Session`, `Command`, `CommandFinished`, `Snapshot`, `FileSystem`, `NetworkPolicy`, `Client` are unchanged.
- No exported name anywhere starts with `Sandbox` other than `Sandbox` itself.

## Logging: none inside the SDK

Decided by the requester on 2026-12-03: accept a `*slog.Logger` only if the two existing SDKs allow logging; otherwise logging is the caller's concern, and the caller logs what the SDK returns.

Neither SDK allows it:

- TypeScript: no logger parameter anywhere. `BaseClient` has a `debug` flag that prints one line per request (`base-client.ts:83`), but `APIClient` hard-codes `debug: false` (`api-client.ts:183`), so the sandbox client never prints. The only other output is the interactive-login prompts (`utils/log.ts`, used by `dev-credentials.ts`) and one `console.error` in the proxy helper, both out of scope here.
- Python: no `logging` use in `vercel-sandbox` or `vercel-internal-core`. Only `warnings.warn` for deprecations and failed cleanup.

So the Go package takes no logger, writes nothing to stdout or stderr, and does not import `log` or `log/slog`. What it gives the caller to log with:

- Errors carry their context as fields: `APIError` has status, server message, sandbox name, session ID and response headers; `StreamError` has code and session ID.
- Every operation returns its result as plain data (`Info`, `SessionInfo`, `CommandFinished` with exit code and duration).
- Per-request logging (method, URL, status, latency, retries) is done by the caller wrapping `ClientOptions.HTTPClient`'s `Transport`. Each retry attempt is a separate round trip, so a wrapping transport sees all of them. The README shows a 15-line `slog` transport.

## Public API (package `sandbox`)

Shapes below are the contract; exact field lists come from `validators.ts`.

### Credentials and client options

```go
type Credentials struct {
    Token, TeamID, ProjectID string
}

type ClientOptions struct {
    Credentials *Credentials          // nil: resolve from environment
    BaseURL     string                // default https://api.vercel.com
    HTTPClient  *http.Client          // default: no overall timeout (log streams are long-lived)
    AuthHeaders func(ctx context.Context, req *http.Request) (http.Header, error) // replaces Bearer token when set
}
```

Every params struct for a top-level entry point (`CreateParams`, `GetParams`, `ListParams`, ...) embeds `ClientOptions`.

Resolution order, matching `get-credentials.ts` minus the interactive login:

1. Explicit `Credentials`. All three fields required (token optional when `AuthHeaders` is set); a partial set is an error naming the missing fields.
2. `VERCEL_OIDC_TOKEN`: a JWT whose payload carries `owner_id` (team) and `project_id`. Decoded without verification.
3. `VERCEL_TOKEN` + `VERCEL_ORG_ID` or `VERCEL_TEAM_ID` + `VERCEL_PROJECT_ID`.
4. Otherwise `ErrNoCredentials`, with a message pointing at `vercel link` / `vercel env pull`.

OIDC refresh: when the token is a JWT within 5 minutes of `exp`, re-read `VERCEL_OIDC_TOKEN` from the environment before the request and use it if it changed. The TypeScript SDK goes further via `@vercel/oidc` (token file, refresh endpoint); that is out of scope here and noted in the README.

### Sandbox

```go
func Create(ctx context.Context, params CreateParams) (*Sandbox, error)
func Get(ctx context.Context, params GetParams) (*Sandbox, error)          // by name; Resume bool
func GetOrCreate(ctx context.Context, params CreateParams) (*Sandbox, error)
func Fork(ctx context.Context, params ForkParams) (*Sandbox, error)
func List(ctx context.Context, params ListParams) (*Page, error)    // plus All() iter.Seq2[*Info, error]

type Sandbox struct { /* unexported client + metadata */ }

func (s *Sandbox) Info() Info            // plain struct snapshot of metadata
func (s *Sandbox) Name() string
func (s *Sandbox) Session() *Session            // current session
func (s *Sandbox) FS() *FileSystem
func (s *Sandbox) Domain(port int) (string, error)
func (s *Sandbox) RunCommand(ctx, RunCommandParams) (*CommandFinished, error)
func (s *Sandbox) StartCommand(ctx, RunCommandParams) (*Command, error)    // TS: detached: true
func (s *Sandbox) GetCommand(ctx, cmdID string) (*Command, error)
func (s *Sandbox) MkDir(ctx, path string) error
func (s *Sandbox) ReadFile(ctx, ReadFileParams) (io.ReadCloser, error)     // ErrNotExist-style nil? see below
func (s *Sandbox) ReadFileBytes(ctx, ReadFileParams) ([]byte, error)
func (s *Sandbox) DownloadFile(ctx, src ReadFileParams, dstLocalPath string, opts DownloadOptions) (string, error)
func (s *Sandbox) WriteFiles(ctx, []File) error
func (s *Sandbox) OpenInteractive(ctx) (*InteractiveSession, error)
func (s *Sandbox) Stop(ctx, StopParams) (*StopResult, error)
func (s *Sandbox) Update(ctx, UpdateParams) error
func (s *Sandbox) UpdateNetworkPolicy(ctx, NetworkPolicy) error
func (s *Sandbox) ExtendTimeout(ctx, d time.Duration) error
func (s *Sandbox) Snapshot(ctx, SnapshotParams) (*Snapshot, error)
func (s *Sandbox) Delete(ctx) error
func (s *Sandbox) ListSessions(ctx, ListSessionsParams) (*SessionPage, error)
func (s *Sandbox) ListSnapshots(ctx, ListSnapshotsParams) (*SnapshotPage, error)
// users and groups
func (s *Sandbox) DefaultUser(ctx) (UserInfo, error)
func (s *Sandbox) CreateUser(ctx, username string, opts CreateUserParams) (*User, error)
func (s *Sandbox) AsUser(username string) *User
func (s *Sandbox) CreateGroup / AddUserToGroup / RemoveUserFromGroup
```

`CreateParams` carries every field `createSandbox` sends on `POST /v3/sandboxes`: name, source (git / tarball / snapshot, as a `Source` interface with three concrete types), ports, timeout, resources (vcpus), persistent (`false`, `true` or `"processes"`, modelled as a small `Persistence` type), image, architecture, network policy, network ID, env, tags, snapshot expiration, expiry notification lead time, keep-last-snapshots, mounts, region, failover regions, credentials for private images.

Durations are `time.Duration` in Go and converted to milliseconds on the wire. Timestamps are `time.Time`, converted from epoch milliseconds.

**Auto-resume.** As in TypeScript `withResume`: when a session-scoped call fails because the session is stopped, a persistent sandbox re-fetches itself with resume, swaps in the new session, and retries the call once. Concurrent callers share one resume (mutex + in-flight flag). The exact error conditions that trigger it are in `sandbox.ts` `withResume`.

**Missing files.** `ReadFile` returns `(nil, nil)` in TypeScript for a 404. In Go it returns an error satisfying `errors.Is(err, fs.ErrNotExist)`.

### Session

`Session` exposes the same command and file operations as `Sandbox`, bound to one session ID, without auto-resume, plus `ID()`, `Info() SessionInfo`, `Stop`, `Update`, `ExtendTimeout`, `Snapshot`. `Sandbox` delegates to its current `Session`.

Both satisfy an exported `ExecutionContext` interface (`RunCommand`, `StartCommand`, `MkDir`, `ReadFile`, `ReadFileBytes`, `WriteFiles`), which `FileSystem` and `User` build on.

### Commands

```go
type RunCommandParams struct {
    Cmd    string
    Args   []string
    Cwd    string
    Env    map[string]string
    Sudo   bool
    Stdout io.Writer        // live output, optional
    Stderr io.Writer
    Stdin  io.Reader        // optional; piped then closed
    AttachStdin bool        // StartCommand only: keep stdin open for WriteStdin
    Timeout time.Duration
}

type Command struct { ID, Cwd string; StartedAt time.Time; ... }
func (c *Command) Logs(ctx) iter.Seq2[LogLine, error]   // LogLine{Stream: "stdout"|"stderr", Data string}
func (c *Command) Wait(ctx) (*CommandFinished, error)
func (c *Command) Output(ctx, stream OutputStream) (string, error)  // stdout | stderr | both
func (c *Command) Stdout(ctx) (string, error)
func (c *Command) Stderr(ctx) (string, error)
func (c *Command) Kill(ctx, signal string) error        // default SIGTERM
func (c *Command) WriteStdin(ctx, data []byte) error
func (c *Command) CloseStdin(ctx) error

type CommandFinished struct { *Command; ExitCode int; Duration time.Duration }
```

A non-zero exit code is not an error; callers check `ExitCode`.

Behaviours to carry over from `api-client.ts`:

- `RunCommand` posts with `wait: true` and reads an `application/x-ndjson` stream: first record is the command, then log lines, then the finished command. No retry on this POST.
- If the stream drops before the finished record, fall back to the logs endpoint (skipping bytes already delivered, counted per stream) and then `GET cmd/{id}?wait=true`.
- `Logs` reconnects up to 2 times with 200ms, 400ms backoff on connection loss, skipping already-delivered bytes. A record with `stream: "error"` becomes a `*StreamError{Code, Message, SessionID}`.
- Stdin writes carry an offset so a retried write is not applied twice; see `writeCommandStdin` and `command.ts` `enqueueStdin` for the 504 handling.

### Files

`File{Path string; Content io.Reader or []byte; Mode fs.FileMode}`. `WriteFiles` streams a gzipped tar to `fs/write` (`archive/tar` + `compress/gzip` through an `io.Pipe`), with paths normalised relative to the extract directory as in `utils/normalizePath.ts`. An `io.Reader` content without a known size is buffered to learn its size; a `Size` field avoids that.

`FileSystem` (from `filesystem.ts`) offers `ReadFile`, `WriteFile`, `AppendFile`, `Mkdir`, `ReadDir`, `Stat`, `Lstat`, `Remove`, `RemoveAll`, `Rmdir`, `Rename`, `CopyFile`, `Access`, `Exists`, `Chmod`, `Chown`, `Symlink`, `Readlink`, `Realpath`, `Truncate`, `MkdirTemp`. Names follow Go's `os` package where one exists. Each is implemented with the same shell commands the TypeScript version runs. `Stat` returns a type implementing `fs.FileInfo`; `ReadDir` returns `[]fs.DirEntry`.

### Users

`User` (from `sandbox-user.ts`): runs commands and file operations as a given Linux user by wrapping commands with `sudo -u`, with the same username and group validation (`^[a-z_][a-z0-9_-]*$`, max 32). `ErrUserAlreadyExists` for the duplicate case.

### Snapshots

```go
func GetSnapshot(ctx, GetSnapshotParams) (*Snapshot, error)
func ListSnapshots(ctx, ListSnapshotsParams) (*SnapshotPage, error)
func SnapshotTree(ctx, SnapshotTreeParams) (*SnapshotTreePage, error)
func (s *Snapshot) Delete(ctx) error
```

### Network policy

`NetworkPolicy` is a struct that marshals to the three request forms: `"allow-all"`, `"deny-all"`, or an object with `Allow` (domain list, or domain to rules map with match / transform / forward URL / direct response) and `Subnets{Allow, Deny}`. Conversion to and from the API form follows `utils/network-policy.ts` (`toAPINetworkPolicy`, `fromAPINetworkPolicy`), including the legacy `custom` response form. Client-side validation of rules mirrors `validators.ts` (one of transform / forwardURL / response per rule; direct-response constraints).

`ParseNetworkPolicy` (the CLI string parser in `utils/network-policy.ts`) is included, since it is exported from the TypeScript package.

### Errors

```go
type APIError struct {
    StatusCode  int
    Message     string          // "Status code 404 is not ok: <server message>"
    Body        []byte
    SandboxName string
    SessionID   string
    Header      http.Header
}
type StreamError struct { Code, Message, SessionID string }
var ErrNoCredentials, ErrUserAlreadyExists error
```

`APIError` with status 404 satisfies `errors.Is(err, fs.ErrNotExist)`.

## Transport (`internal/apiclient`)

- Base URL `https://api.vercel.com`; every request carries `teamId` as a query parameter, `content-type: application/json`, `Authorization: Bearer <token>` (unless `AuthHeaders`), and `user-agent: vercel-sandbox-go/<version> (Go/<runtime.Version()>; <GOOS>/<GOARCH>)`.
- Retry as in `with-retry.ts`: up to 2 retries, backoff from 400ms with factor 2 and jitter, on network errors, 429 and 5xx. On 429, honour `Retry-After` up to 20s; beyond that return immediately. After retries are exhausted return the last response as an `APIError`. Context cancellation stops retries at once. Requests with a non-replayable streaming body are not retried.
- Responses are decoded with `encoding/json` into structs; unknown fields are ignored, missing required fields are tolerated rather than rejected (the TypeScript SDK validates with zod; Go leaves zero values).
- AI-agent suffix in the user agent (`detect-agent.ts`) is left out.

## Testing

- Unit tests per file, table-driven, against `httptest.Server` handlers that assert method, path, query and body and return canned JSON or ndjson.
- Must cover: credential resolution order and partial-credential errors; retry on 5xx and 429 with `Retry-After`; ndjson command stream happy path; stream drop then fallback; log reconnect with byte skipping; stream error record; tar upload contents (decode the gzip tar in the handler); auto-resume retrying once; network policy round trip for all three forms; pagination iterator.
- The TypeScript `*.test.ts` files next to each source file are the catalogue of cases worth porting.
- No live tests run in this build (no credentials). `examples/basics` is provided for the requester to run with real credentials.
- `go vet ./...` and `go test -race ./...` clean.

## Left to the builder

- Exact struct field lists (copy from `validators.ts`).
- File split inside the package.
- Unexported helper design, including whether `internal/apiclient` stays a separate package or folds in.
- Which TypeScript test cases beyond the "must cover" list are worth porting.
- README content beyond install, credentials, and one example per area.

## Open questions for the requester

1. **Where it runs.** On Vercel or CI only, or also long-running on a developer machine? The design re-reads `VERCEL_OIDC_TOKEN` near expiry and nothing more. A long-running local process would start failing once a pulled token expires (they are short-lived). Supporting that means porting the token-file and refresh behaviour of `@vercel/oidc`, whose source is not in the reference trees. Until answered: the cut stands, and credential resolution sits behind one unexported interface so a fuller source can be added without touching callers.
2. ~~Who owns the module.~~ Answered: `github.com/philipmuir/vercel-sandbox-go`. See Naming and layout.

## Build notes

- `vercel-sandbox-go` is not a git repository. The builder does not run `git init` or commit unless the requester asks.
- Tests share one unexported fake of the API built on `httptest`. It is written so it could be exported later as a mock package, but is not exported now.

## Calls made without the requester

- Package at the module root; local directory renamed to `vercel-sandbox-go`.
- Everything under Non-goals.
- Standard library only; Go 1.24 minimum.
- `RunCommand` / `StartCommand` split instead of a `Detached` flag.
- 404 on file read is an error, not a nil result.
- OIDC refresh limited to re-reading the environment variable.

## As built (2026-12-03)

Where the implementation departs from the text above. In each case the TypeScript source or a Go constraint decided it.

- **Auto-resume applies to every sandbox**, not only persistent ones. TypeScript `withResume` makes no such distinction; the API decides whether a resume is possible.
- **No `internal/apiclient` package.** The transport is unexported code in the root package (`transport.go`, `ndjson.go`), as the design allowed.
- **`ParseNetworkPolicy` takes JSON bytes.** The TypeScript function takes an already-parsed value, not a CLI string as the design said.
- **`FileSystem.ReadDir` asks `find` for size, permissions and mtime as well as name and type**, so each `fs.DirEntry` can answer `Info()` without a second command. TypeScript asks for name and type only.
- **`FileSystem` errors are classified from stderr** into `fs.ErrNotExist`, `fs.ErrExist` and `fs.ErrPermission`; anything else keeps the command's message. TypeScript reports every other failure as `EACCES`.
- **`Sandbox.Stop` takes no parameters** and `Sandbox.Delete` takes `DeleteParams`; `AsUser` returns an error for an invalid name instead of panicking.
- **A stdin reader that blocks forever** can leave its copying goroutine running after the command ends; a `Read` cannot be interrupted. Documented on `RunCommandParams.Stdin`.
- **Private `__`-prefixed parameters** of the TypeScript SDK are not supported.
- **On a 429 with `Retry-After`**, the client waits that long and then the normal backoff, as TypeScript does.
