# Examples

Each directory is a runnable program:

```sh
go run ./examples/basics
```

They all talk to the real API, so they need credentials: either `VERCEL_OIDC_TOKEN` (run `vercel link` then `vercel env pull`), or `VERCEL_TOKEN` with `VERCEL_TEAM_ID` and `VERCEL_PROJECT_ID`. They create real sandboxes, which are billed while running.

On exit each example stops its sandbox and leaves it in place, so you can inspect it in the dashboard or resume it. A stopped sandbox is not billed for compute. Pass `--cleanup` to delete it instead, along with any snapshots it took and any drives it made:

```sh
go run ./examples/basics --cleanup
```

The ending is shared by all examples and lives in [`internal/teardown`](internal/teardown/teardown.go).

| Example | What it shows | Ported from |
|---|---|---|
| [`basics`](basics/main.go) | Commands, environment variables, scripts, a background process and signals, then stop, update, resume and delete | TypeScript `sandbox-basics` |
| [`install-packages`](install-packages/main.go) | Installing a system package as root and using it | TypeScript `install-packages` |
| [`dev-server`](dev-server/main.go) | Cloning a repository, starting a server in the background, its public URL, shutting down on Ctrl-C | TypeScript `dev-server` |
| [`private-repo`](private-repo/main.go) | Creating a sandbox from a private Git repository. Needs `GIT_REPO_URL` and `GIT_ACCESS_TOKEN` | TypeScript `private-repo` |
| [`snapshots`](snapshots/main.go) | Snapshotting a filesystem and starting a new sandbox from it | TypeScript `filesystem-snapshots`, Python `sandbox_03_snapshot_restore` |
| [`charts`](charts/main.go) | Running a Python script that draws a chart and downloading the image | TypeScript `charts-python`, with a fixed script in place of a generated one |
| [`script-runner`](script-runner/main.go) | Wrapping a script as a function: upload, cut off the network, run, read the result | Python `sandbox_02_sync_script_runner` |
| [`sessions-and-resume`](sessions-and-resume/main.go) | A persistent sandbox across sessions: passive fetch, automatic resume, a handle pinned to one session | Python `sandbox_05_sessions_and_resume` |
| [`streaming-files`](streaming-files/main.go) | Uploading and downloading a large file without holding it in memory | Python `sandbox_06_streaming_files` |
| [`fork`](fork/main.go) | Copying a sandbox and changing the copy in isolation | Python `sandbox_07_fork` |
| [`standalone-client`](standalone-client/main.go) | Injecting one `Client` into a service, request logging with `slog`, per-attempt and whole-call time limits | Python `sandbox_08_standalone_client` |
| [`users`](users/main.go) | One function run as the sandbox, a session and two Linux users; file isolation; a shared group directory | Python `sandbox_10_users` |
| [`network-policy`](network-policy/main.go) | Allowing one API only, with its token injected by the network layer and never present in the sandbox | Python `sandbox_01_async_code_review` |
| [`drives`](drives/main.go) | Creating a drive, listing drives, mounting it in a sandbox, and reading it back through a read-only snapshot mount | TypeScript `@vercel/drives` README |
| [`drive-fork`](drive-fork/main.go) | Forking a drive and changing the fork while a snapshot of the source stays as it was | Python `sandbox_10_drive_fork` |
| [`drive-workers`](drive-workers/main.go) | Seeding a base drive and giving a worker its own writable fork | TypeScript drive example in the Vercel Sandbox skill |

## Not ported

- TypeScript `ai-example` and `workflow-code-runner`: Next.js applications built around a language model and Vercel Workflows.
- Python `sandbox_04_dev_server`: covered by `dev-server`.
- Python `sandbox_09_interactive_session`: needs a terminal client, which this SDK does not include.
- Python `sandbox_10_mcp_everything`: needs an MCP client library.
