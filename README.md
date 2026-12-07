# vercel-sandbox-go

An unofficial Go client for [Vercel Sandbox](https://vercel.com/docs/vercel-sandbox): create sandboxes, run commands in them, move files in and out, and snapshot them.

It is a port of the TypeScript SDK, [`@vercel/sandbox`](https://github.com/vercel/sandbox) 5.1.0, and talks to the same API. It is not published or supported by Vercel.

- Standard library only, no dependencies.
- Go 1.24 or later.

## Install

```sh
go get github.com/philipmuir/go-vercel-sandbox
```

The import path ends in `go-vercel-sandbox` but the package is named `sandbox`. Name it explicitly in the import so the code reads clearly, or pick an alias if `sandbox` collides with a name of your own:

```go
import sandbox "github.com/philipmuir/go-vercel-sandbox"

import vsb "github.com/philipmuir/go-vercel-sandbox" // aliased
```

## Quick start

```go
ctx := context.Background()

sb, err := sandbox.Create(ctx, sandbox.CreateParams{
	Image:   "vercel/sandbox/node:24",
	Timeout: 5 * time.Minute,
})
if err != nil {
	return err
}
defer sb.Stop(context.WithoutCancel(ctx))

res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{
	Cmd:    "node",
	Args:   []string{"--version"},
	Stdout: os.Stdout,
})
if err != nil {
	return err
}
fmt.Println("exit code:", res.ExitCode)
```

There are thirteen runnable programs in [`examples`](examples/README.md), ported from the TypeScript and Python SDKs' examples.

## Credentials

Credentials are a token, a team ID and a project ID. They are looked for in this order:

1. `ClientOptions.Credentials`, passed to `NewClient`.
2. `VERCEL_OIDC_TOKEN`. The team and project are read from the token. Locally, run `vercel link` then `vercel env pull` to get one.
3. `VERCEL_TOKEN` with `VERCEL_ORG_ID` (or `VERCEL_TEAM_ID`) and `VERCEL_PROJECT_ID`.

If none is found, the error satisfies `errors.Is(err, sandbox.ErrNoCredentials)`.

The package-level functions (`sandbox.Create`, `sandbox.Get`, ...) use a default client built from the environment on first use. For anything else, build a client; construction does no network I/O:

```go
client, err := sandbox.NewClient(sandbox.ClientOptions{
	Credentials: &sandbox.Credentials{Token: token, TeamID: teamID, ProjectID: projectID},
})
sb, err := client.Create(ctx, sandbox.CreateParams{})
```

**OIDC tokens expire.** When the token in use is within five minutes of expiring, the client re-reads `VERCEL_OIDC_TOKEN` and uses the new value if it changed. On Vercel that is enough. A long-running process on a developer machine will start failing once a pulled token expires, because nothing refreshes its environment; use a `VERCEL_TOKEN` there. The TypeScript SDK's browser login and token-file refresh are not ported.

## Contexts, timeouts and retries

Every call that does I/O takes a `context.Context` first. Cancelling it stops the call, including a command or log stream in progress. A context deadline bounds the whole operation, retries included.

Requests are retried up to twice on network errors, 429 and 5xx responses, with jittered exponential backoff from 400ms. A `Retry-After` of up to 20 seconds is honoured; a longer one is returned to you at once as an `*APIError`. Mutations are retried too, as in the TypeScript SDK, so a lost response can cause a mutation to repeat. The request behind `RunCommand` and file uploads are never retried.

`ClientOptions.RequestTimeout` sets a per-attempt limit for ordinary requests. It does not apply to command streams, log streams, waits or uploads.

## Commands

`RunCommand` waits for the command to exit. A non-zero exit code is a result, not an error:

```go
res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{
	Cmd:  "sh",
	Args: []string{"-c", "npm test"},
	Cwd:  "/vercel/sandbox/app",
	Env:  map[string]string{"CI": "1"},
})
if err != nil {
	return err // the command could not be run or followed
}
if res.ExitCode != 0 {
	stderr, _ := res.Stderr(ctx)
	return fmt.Errorf("tests failed: %s", stderr)
}
```

`Stdout`, `Stderr` (`io.Writer`) and `Stdin` (`io.Reader`) work as in `os/exec`. `OnStart` gives you the command, and so its ID, while `RunCommand` is still waiting.

`StartCommand` returns as soon as the command has started:

```go
cmd, err := sb.StartCommand(ctx, sandbox.RunCommandParams{Cmd: "npm", Args: []string{"run", "dev"}})

for line, err := range cmd.Logs(ctx) {
	if err != nil {
		return err
	}
	fmt.Print(line.Data) // line.Stream is sandbox.Stdout or sandbox.Stderr
	if strings.Contains(line.Data, "ready") {
		break // closes the stream
	}
}

cmd.Kill(ctx, sandbox.SIGTERM)
fin, err := cmd.Wait(ctx)
```

If you pass `Stdout`, `Stderr` or `Stdin` to `StartCommand`, they are served in the background until the command exits; `cmd.Wait` waits for them and `cmd.Close` stops them early without stopping the command.

A dropped log connection is retried without repeating output you already received. If the sandbox stops mid-stream, the error is a `*sandbox.StreamError`.

To feed input over time, start with `AttachStdin: true` and use `cmd.WriteStdin` and `cmd.CloseStdin`.

### If you want a channel

The API uses iterators rather than channels: the loop runs on your goroutine, the error arrives in-band, and `break` cleans up. To bridge to a channel, wrap the iterator in a goroutine you own:

```go
ch := make(chan sandbox.LogLine)
go func() {
	defer close(ch)
	for line, err := range cmd.Logs(ctx) {
		if err != nil {
			return
		}
		select {
		case ch <- line:
		case <-ctx.Done():
			return
		}
	}
}()
```

## Files

```go
err := sb.WriteFiles(ctx, []sandbox.File{
	{Path: "app/config.json", Content: cfg},
	{Path: "/usr/local/bin/run", Content: script, Mode: 0o755},
	{Path: "data.bin", Reader: f, Size: size}, // streamed
})

data, err := sb.ReadFileBytes(ctx, sandbox.ReadFileParams{Path: "app/out.json"})
if errors.Is(err, fs.ErrNotExist) {
	// no such file
}

rc, err := sb.ReadFile(ctx, sandbox.ReadFileParams{Path: "big.log"}) // io.ReadCloser
path, err := sb.DownloadFile(ctx, sandbox.ReadFileParams{Path: "report.pdf"}, "./out/report.pdf",
	sandbox.DownloadOptions{MkdirAll: true})
```

Uploads are streamed as a gzipped tar and never held in memory, except a `Reader` given without a `Size`.

`sb.FS()` offers the operations of package `os`: `ReadFile`, `WriteFile`, `AppendFile`, `Mkdir`, `MkdirAll`, `ReadDir`, `Stat`, `Lstat`, `Remove`, `RemoveAll`, `Rmdir`, `Rename`, `CopyFile`, `Exists`, `Access`, `Chmod`, `Chown`, `Symlink`, `Readlink`, `Realpath`, `Truncate`, `MkdirTemp`. They return `fs.FileInfo` and `fs.DirEntry`, and report failures as `*fs.PathError`. Most run a command inside the sandbox, so they need a running session and coreutils in the image.

## Lifecycle

```go
sb, err := sandbox.Get(ctx, sandbox.GetParams{Name: "my-sandbox"})
sb, err := sandbox.GetOrCreate(ctx, sandbox.GetOrCreateParams{CreateParams: sandbox.CreateParams{Name: "my-sandbox"}})
sb, err := sandbox.Fork(ctx, sandbox.ForkParams{SourceSandbox: "my-sandbox"})

page, err := sandbox.List(ctx, sandbox.ListParams{Tags: map[string]string{"env": "staging"}})
for info, err := range page.All(ctx) { // walks every page
	...
}

err = sb.Update(ctx, sandbox.UpdateParams{Timeout: 30 * time.Minute, Tags: map[string]string{"env": "prod"}})
err = sb.ExtendTimeout(ctx, 10*time.Minute)
res, err := sb.Stop(ctx)
err = sb.Delete(ctx, sandbox.DeleteParams{})
```

A sandbox outlives the sessions that run it. If an operation on a `*Sandbox` finds the session stopped, the sandbox is resumed once and the operation retried; concurrent callers share that one resume, and a command that already started is never run a second time. `sb.Session()` returns a handle pinned to the current session, which never resumes.

`Update` sends only the fields you set. Where "unset" and "empty" differ, a nil map or slice means leave alone and an empty one means clear; `sandbox.Ptr` helps with pointer fields such as `SnapshotExpiration: sandbox.Ptr(time.Duration(0))`.

## Snapshots

```go
snap, err := sb.Snapshot(ctx, sandbox.SnapshotParams{}) // stops the session
sb2, err := sandbox.Create(ctx, sandbox.CreateParams{Source: sandbox.SnapshotSource{SnapshotID: snap.ID()}})

snap, err = sandbox.GetSnapshot(ctx, id)
page, err := sandbox.ListSnapshots(ctx, sandbox.ListSnapshotsParams{})
err = snap.Delete(ctx)
```

## Drives

A drive is a directory that outlives the sandboxes it is mounted into. It belongs to one project and one region, and a sandbox can only mount a drive in its own region.

```go
drive, err := sandbox.GetOrCreateDrive(ctx, sandbox.GetOrCreateDriveParams{Name: "workspace", Region: "iad1"})
sb, err := sandbox.Create(ctx, sandbox.CreateParams{
	Region: drive.Info().Region,
	Mounts: map[string]sandbox.Mount{"/data": drive.Mount()},
})

drive, err = sandbox.GetDrive(ctx, "workspace")
page, err := sandbox.ListDrives(ctx, sandbox.ListDrivesParams{})
fork, err := drive.Fork(ctx, "workspace-copy") // an independent, writable copy
err = fork.Delete(ctx)
```

Only one sandbox at a time can mount a drive read-write, and what it wrote is saved when it stops. Any number can mount a read-only copy: `drive.SnapshotMount()` takes one when the sandbox starts, and `drive.Snapshot(ctx, "v1")` saves a named version whose `Mount()` can be reused. A new drive belongs to root, so give the directory to the user that will write there. A drive that has never been written cannot be forked.

## Network policy

```go
sandbox.AllowAll()
sandbox.DenyAll()

&sandbox.NetworkPolicy{
	Allow: []string{"registry.npmjs.org", "*.github.com"},
	Rules: map[string][]sandbox.NetworkPolicyRule{
		"api.example.com": {{
			Match:     &sandbox.NetworkPolicyMatch{Method: []string{"GET"}},
			Transform: []sandbox.NetworkTransformer{{Headers: map[string]string{"Authorization": "Bearer " + secret}}},
		}},
	},
	Subnets: &sandbox.NetworkPolicySubnets{Deny: []string{"10.0.0.0/8"}},
}
```

Pass one in `CreateParams.NetworkPolicy` or `UpdateParams.NetworkPolicy`. Policies are validated before any request is sent. `sandbox.ParseNetworkPolicy` reads one from JSON.

## Users and groups

```go
alice, err := sb.CreateUser(ctx, "alice") // errors.Is(err, sandbox.ErrUserAlreadyExists)
res, err := alice.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "whoami"})
err = alice.WriteFiles(ctx, []sandbox.File{{Path: "notes.txt", Content: notes}}) // in /home/alice, owned by alice

group, err := sb.CreateGroup(ctx, "devs") // shared directory at /shared/devs
err = alice.AddToGroup(ctx, "devs")
```

## Errors

| Error | Meaning |
|---|---|
| `*sandbox.APIError` | The API answered with a failure. Carries `StatusCode`, `Message`, `Code`, `Body`, `Header`, and the `SandboxName` or `SessionID` addressed. |
| `*sandbox.StreamError` | The API reported an error inside a command or log stream. |
| `fs.ErrNotExist` | Matches any 404: a missing sandbox, snapshot or file. |
| `sandbox.ErrNoCredentials` | No credentials were given or found. |
| `sandbox.ErrUserAlreadyExists` | `CreateUser` with a name already taken. |
| `*sandbox.NetworkPolicyError` | A network policy failed validation. |
| `context.Canceled`, `context.DeadlineExceeded` | Returned as they are. |

## Logging

The SDK does not log and takes no logger, like the TypeScript and Python SDKs. Log what it returns: errors carry their context as fields, and results are plain data.

To log every HTTP request, wrap the transport of the client you pass in. Each retry is a separate round trip, so you see every attempt:

```go
type loggingTransport struct {
	next http.RoundTripper
	log  *slog.Logger
}

func (t loggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.next.RoundTrip(req)
	attrs := []any{"method", req.Method, "path", req.URL.Path, "duration", time.Since(start)}
	if err != nil {
		t.log.ErrorContext(req.Context(), "sandbox request failed", append(attrs, "error", err)...)
		return nil, err
	}
	t.log.InfoContext(req.Context(), "sandbox request", append(attrs, "status", resp.StatusCode)...)
	return resp, nil
}

client, err := sandbox.NewClient(sandbox.ClientOptions{
	HTTPClient: &http.Client{Transport: loggingTransport{http.DefaultTransport, slog.Default()}},
})
```

The token travels in a header, so the URL is safe to log. Request bodies are not: they can contain environment variables and secrets.

## Not included

These parts of the TypeScript SDK are not ported:

- Interactive browser login and reading the Vercel CLI's linked-project files.
- `defineSandboxProxy`.
- The mock server package.
- Serialization for workflow runtimes.
- A terminal client. `OpenInteractive` returns the URL and token; connecting is up to you.
- Private `__`-prefixed parameters.

## Development

```sh
go vet ./...
go test -race ./...
```

Tests run against a local fake of the API and need no credentials or network.

There is also an opt-in suite that runs the client against the TypeScript SDK's own mock of the API; see [`test/integration`](test/integration/README.md).

## Licence

Apache-2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE).
