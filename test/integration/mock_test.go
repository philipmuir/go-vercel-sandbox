package integration_test

// Integration tests against the in-memory mock of the Sandbox API that
// ships with the TypeScript SDK (packages/vercel-sandbox-mock in
// github.com/vercel/sandbox). The mock implements the HTTP API and runs
// commands in an emulated shell, so these tests exercise the Go client
// against a second, independent implementation of the protocol.
//
// They are opt-in: without SANDBOX_MOCK_DIR every test is skipped. See
// README.md in this directory for how to run them and what the mock cannot
// check.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sandbox "github.com/philipmuir/vercel-sandbox-go"
)

var bridge struct {
	once sync.Once
	cmd  *exec.Cmd
	url  string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if bridge.cmd != nil && bridge.cmd.Process != nil {
		bridge.cmd.Process.Kill()
		bridge.cmd.Wait()
	}
	os.Exit(code)
}

func startBridge() {
	mockDir := os.Getenv("SANDBOX_MOCK_DIR")
	bun, err := exec.LookPath("bun")
	if err != nil {
		bridge.err = errors.New("bun is not on PATH")
		return
	}
	dir, err := filepath.Abs("mockbridge")
	if err != nil {
		bridge.err = err
		return
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules")); err != nil {
		bridge.err = fmt.Errorf("bridge dependencies are missing: run `bun install` in %s", dir)
		return
	}
	cmd := exec.Command(bun, "bridge.ts")
	cmd.Dir = dir
	// The mock's sources live outside this module; NODE_PATH lets them find
	// the bridge's copies of their dependencies.
	cmd.Env = append(os.Environ(), "SANDBOX_MOCK_DIR="+mockDir, "NODE_PATH="+filepath.Join(dir, "node_modules"))
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		bridge.err = err
		return
	}
	if err := cmd.Start(); err != nil {
		bridge.err = err
		return
	}
	bridge.cmd = cmd

	ready := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if port, ok := strings.CutPrefix(sc.Text(), "listening "); ok {
				ready <- port
			}
		}
		close(ready)
	}()
	select {
	case port, ok := <-ready:
		if !ok {
			bridge.err = errors.New("the mock bridge exited before it was ready")
			return
		}
		bridge.url = "http://127.0.0.1:" + port
	case <-time.After(30 * time.Second):
		bridge.err = errors.New("the mock bridge did not start within 30s")
	}
}

// mockClient returns a client talking to the bridged mock, starting the
// bridge on first use. The mock's state is shared by all tests, so each test
// uses its own sandbox names.
func mockClient(t *testing.T) *sandbox.Client {
	t.Helper()
	if os.Getenv("SANDBOX_MOCK_DIR") == "" {
		t.Skip("SANDBOX_MOCK_DIR is not set; skipping tests against the TypeScript mock")
	}
	bridge.once.Do(startBridge)
	if bridge.err != nil {
		t.Fatalf("cannot start the mock bridge: %v", bridge.err)
	}
	c, err := sandbox.NewClient(sandbox.ClientOptions{
		Credentials: &sandbox.Credentials{Token: "mock-sandbox-token", TeamID: "mock-team", ProjectID: "mock-project"},
		BaseURL:     bridge.url,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mockCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// uniqueName returns a sandbox name no other test uses.
func uniqueName(t *testing.T, prefix string) string {
	t.Helper()
	return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
}

func mustCreate(t *testing.T, c *sandbox.Client, params sandbox.CreateParams) *sandbox.Sandbox {
	t.Helper()
	sb, err := c.Create(mockCtx(t), params)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		sb.Delete(ctx, sandbox.DeleteParams{})
	})
	return sb
}

func run(t *testing.T, ec sandbox.ExecutionContext, cmd string, args ...string) (stdout string, exit int) {
	t.Helper()
	res, err := ec.RunCommand(mockCtx(t), sandbox.RunCommandParams{Cmd: cmd, Args: args})
	if err != nil {
		t.Fatalf("%s %v: %v", cmd, args, err)
	}
	out, err := res.Stdout(mockCtx(t))
	if err != nil {
		t.Fatalf("stdout of %s: %v", cmd, err)
	}
	return out, res.ExitCode
}

func TestMockCreateReportsMetadata(t *testing.T) {
	c := mockClient(t)
	name := uniqueName(t, "meta")
	sb := mustCreate(t, c, sandbox.CreateParams{
		Name:    name,
		Ports:   []int{3000},
		Timeout: 10 * time.Minute,
		VCPUs:   4,
		Tags:    map[string]string{"suite": "go"},
		Env:     map[string]string{"GREETING": "hi"},
	})
	info := sb.Info()
	if info.Name != name || info.Status != sandbox.StatusRunning {
		t.Fatalf("info=%+v", info)
	}
	if info.Timeout != 10*time.Minute {
		t.Errorf("timeout=%v, want 10m (milliseconds on the wire)", info.Timeout)
	}
	if info.VCPUs != 4 {
		t.Errorf("vcpus=%d, want 4", info.VCPUs)
	}
	if info.Tags["suite"] != "go" {
		t.Errorf("tags=%v", info.Tags)
	}
	if info.CreatedAt.IsZero() || time.Since(info.CreatedAt) > time.Hour {
		t.Errorf("createdAt=%v, want a recent time", info.CreatedAt)
	}
	sess := sb.Session()
	if sess == nil || sess.ID() == "" || sess.ID() != info.CurrentSessionID {
		t.Fatalf("session=%v current=%q", sess, info.CurrentSessionID)
	}
	if si := sess.Info(); si.Status != sandbox.StatusRunning || si.Cwd == "" {
		t.Errorf("session info=%+v", si)
	}
	url, err := sb.Domain(3000)
	if err != nil || !strings.HasPrefix(url, "https://") || !strings.HasSuffix(url, ".vercel.run") {
		t.Errorf("Domain(3000)=%q, %v", url, err)
	}
	if _, err := sb.Domain(9999); err == nil {
		t.Error("Domain of an unexposed port must fail")
	}
	// Environment set at creation reaches commands.
	if out, _ := run(t, sb, "sh", "-c", "echo $GREETING"); strings.TrimSpace(out) != "hi" {
		t.Errorf("sandbox env not applied: %q", out)
	}
}

func TestMockRunCommand(t *testing.T) {
	c := mockClient(t)
	sb := mustCreate(t, c, sandbox.CreateParams{})
	ctx := mockCtx(t)

	var stdout, stderr bytes.Buffer
	var started string
	res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{
		Cmd:     "sh",
		Args:    []string{"-c", "echo out; echo err >&2; exit 3"},
		Stdout:  &stdout,
		Stderr:  &stderr,
		OnStart: func(cmd *sandbox.Command) { started = cmd.ID },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 {
		t.Errorf("exit=%d, want 3", res.ExitCode)
	}
	if stdout.String() != "out\n" || stderr.String() != "err\n" {
		t.Errorf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if started == "" || started != res.ID {
		t.Errorf("OnStart saw %q, result is %q", started, res.ID)
	}
	if out, _ := res.Stdout(ctx); out != "out\n" {
		t.Errorf("Stdout()=%q", out)
	}
	if out, _ := res.Stderr(ctx); out != "err\n" {
		t.Errorf("Stderr()=%q", out)
	}

	// Per-command environment reaches the command.
	env, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "printenv", Args: []string{"WHO"}, Env: map[string]string{"WHO": "gopher"}})
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := env.Stdout(ctx); strings.TrimSpace(out) != "gopher" {
		t.Errorf("printenv WHO=%q, want gopher", out)
	}

	// Cwd is honoured. (The mock wants it absolute.)
	sub := sb.Session().Info().Cwd + "/sub"
	if err := sb.MkDir(ctx, "sub"); err != nil {
		t.Fatal(err)
	}
	pwd, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "pwd", Cwd: sub})
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := pwd.Stdout(ctx); strings.TrimSpace(out) != sub {
		t.Errorf("pwd=%q, want %q", out, sub)
	}

	// A handle fetched by ID sees the same output.
	again, err := sb.GetCommand(ctx, res.ID)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := again.Output(ctx, sandbox.Both); err != nil || !strings.Contains(out, "out\n") || !strings.Contains(out, "err\n") {
		t.Errorf("Output(Both)=%q, %v", out, err)
	}
	fin, err := again.Wait(ctx)
	if err != nil || fin.ExitCode != 3 {
		t.Errorf("Wait on a finished command: %+v, %v", fin, err)
	}
}

func TestMockStartCommandLogsAndWait(t *testing.T) {
	c := mockClient(t)
	sb := mustCreate(t, c, sandbox.CreateParams{})
	ctx := mockCtx(t)

	cmd, err := sb.StartCommand(ctx, sandbox.RunCommandParams{Cmd: "sh", Args: []string{"-c", "echo one; echo two >&2; echo three"}})
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut strings.Builder
	for line, err := range cmd.Logs(ctx) {
		if err != nil {
			t.Fatalf("logs: %v", err)
		}
		switch line.Stream {
		case sandbox.Stdout:
			out.WriteString(line.Data)
		case sandbox.Stderr:
			errOut.WriteString(line.Data)
		default:
			t.Errorf("unexpected stream %q", line.Stream)
		}
	}
	if out.String() != "one\nthree\n" || errOut.String() != "two\n" {
		t.Errorf("stdout=%q stderr=%q", out.String(), errOut.String())
	}
	fin, err := cmd.Wait(ctx)
	if err != nil || fin.ExitCode != 0 {
		t.Fatalf("fin=%+v err=%v", fin, err)
	}

	// With writers, Wait returns once the output has been copied.
	var copied bytes.Buffer
	cmd, err = sb.StartCommand(ctx, sandbox.RunCommandParams{Cmd: "echo", Args: []string{"copied"}, Stdout: &copied})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if copied.String() != "copied\n" {
		t.Errorf("copied=%q", copied.String())
	}
}

func TestMockStdin(t *testing.T) {
	c := mockClient(t)
	sb := mustCreate(t, c, sandbox.CreateParams{})
	ctx := mockCtx(t)

	t.Run("reader piped into a blocking run", func(t *testing.T) {
		res, err := sb.RunCommand(ctx, sandbox.RunCommandParams{Cmd: "cat", Stdin: strings.NewReader("alpha\nbeta\n")})
		if err != nil {
			t.Fatal(err)
		}
		if out, _ := res.Stdout(ctx); out != "alpha\nbeta\n" || res.ExitCode != 0 {
			t.Errorf("stdout=%q exit=%d", out, res.ExitCode)
		}
	})

	t.Run("written in pieces to a started command", func(t *testing.T) {
		cmd, err := sb.StartCommand(ctx, sandbox.RunCommandParams{Cmd: "cat", AttachStdin: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, piece := range []string{"one ", "two ", "three\n"} {
			if err := cmd.WriteStdin(ctx, []byte(piece)); err != nil {
				t.Fatalf("write %q: %v", piece, err)
			}
		}
		if err := cmd.CloseStdin(ctx); err != nil {
			t.Fatal(err)
		}
		fin, err := cmd.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if out, _ := fin.Stdout(ctx); out != "one two three\n" {
			t.Errorf("stdout=%q", out)
		}
	})

	t.Run("a large write is chunked and arrives intact", func(t *testing.T) {
		payload := bytes.Repeat([]byte("0123456789abcdef"), 80_000) // 1.28 MB, several chunks
		cmd, err := sb.StartCommand(ctx, sandbox.RunCommandParams{Cmd: "wc", Args: []string{"-c"}, AttachStdin: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.WriteStdin(ctx, payload); err != nil {
			t.Fatal(err)
		}
		if err := cmd.CloseStdin(ctx); err != nil {
			t.Fatal(err)
		}
		fin, err := cmd.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if out, _ := fin.Stdout(ctx); strings.TrimSpace(out) != fmt.Sprint(len(payload)) {
			t.Errorf("wc -c = %q, want %d", strings.TrimSpace(out), len(payload))
		}
	})
}

func TestMockKill(t *testing.T) {
	c := mockClient(t)
	sb := mustCreate(t, c, sandbox.CreateParams{})
	ctx := mockCtx(t)
	// A command waiting on stdin stays alive until signalled.
	cmd, err := sb.StartCommand(ctx, sandbox.RunCommandParams{Cmd: "cat", AttachStdin: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Kill(ctx, sandbox.SIGKILL); err != nil {
		t.Fatal(err)
	}
	fin, err := cmd.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if fin.ExitCode == 0 {
		t.Errorf("exit=%d; a killed command must not report success", fin.ExitCode)
	}
}

func TestMockFiles(t *testing.T) {
	c := mockClient(t)
	sb := mustCreate(t, c, sandbox.CreateParams{})
	ctx := mockCtx(t)

	big := bytes.Repeat([]byte{0xAB}, 300_000)
	err := sb.WriteFiles(ctx, []sandbox.File{
		{Path: "notes.txt", Content: []byte("relative\n")},
		{Path: "deep/er/nested.txt", Content: []byte("nested\n")},
		{Path: "/tmp/abs.txt", Content: []byte("absolute\n")},
		{Path: "run.sh", Content: []byte("#!/bin/sh\necho ran\n"), Mode: 0o755},
		{Path: "big.bin", Reader: bytes.NewReader(big), Size: int64(len(big))},
		{Path: "binary.bin", Content: []byte{0, 1, 2, 255, 254, '\n', 0}},
	})
	if err != nil {
		t.Fatal(err)
	}

	for path, want := range map[string]string{
		"notes.txt":          "relative\n",
		"deep/er/nested.txt": "nested\n",
		"/tmp/abs.txt":       "absolute\n",
	} {
		got, err := sb.ReadFileBytes(ctx, sandbox.ReadFileParams{Path: path})
		if err != nil || string(got) != want {
			t.Errorf("%s: got %q, %v; want %q", path, got, err, want)
		}
	}
	if got, err := sb.ReadFileBytes(ctx, sandbox.ReadFileParams{Path: "binary.bin"}); err != nil || !bytes.Equal(got, []byte{0, 1, 2, 255, 254, '\n', 0}) {
		t.Errorf("binary content not preserved: %v, %v", got, err)
	}

	// Streamed up, streamed down.
	rc, err := sb.ReadFile(ctx, sandbox.ReadFileParams{Path: "big.bin"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || !bytes.Equal(got, big) {
		t.Errorf("big file: read %d bytes, err=%v; want %d identical bytes", len(got), err, len(big))
	}

	// Cwd resolves a relative read.
	if got, err := sb.ReadFileBytes(ctx, sandbox.ReadFileParams{Path: "abs.txt", Cwd: "/tmp"}); err != nil || string(got) != "absolute\n" {
		t.Errorf("read with Cwd: %q, %v", got, err)
	}

	// The relative file landed in the working directory commands run in.
	if out, exit := run(t, sb, "cat", "notes.txt"); out != "relative\n" || exit != 0 {
		t.Errorf("cat notes.txt = %q (exit %d)", out, exit)
	}

	_, err = sb.ReadFileBytes(ctx, sandbox.ReadFileParams{Path: "missing.txt"})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file: got %v, want fs.ErrNotExist", err)
	}

	dst := filepath.Join(t.TempDir(), "out", "notes.txt")
	path, err := sb.DownloadFile(ctx, sandbox.ReadFileParams{Path: "notes.txt"}, dst, sandbox.DownloadOptions{MkdirAll: true})
	if err != nil || path != dst {
		t.Fatalf("download: %q, %v", path, err)
	}
	if data, _ := os.ReadFile(dst); string(data) != "relative\n" {
		t.Errorf("downloaded %q", data)
	}
}

func TestMockFileSystem(t *testing.T) {
	c := mockClient(t)
	sb := mustCreate(t, c, sandbox.CreateParams{})
	ctx := mockCtx(t)
	fsys := sb.FS()

	if err := fsys.MkdirAll(ctx, "proj/src"); err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile(ctx, "proj/src/main.txt", []byte("v1\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := fsys.AppendFile(ctx, "proj/src/main.txt", []byte("v2\n")); err != nil {
		t.Fatal(err)
	}
	if got, err := fsys.ReadFile(ctx, "proj/src/main.txt"); err != nil || string(got) != "v1\nv2\n" {
		t.Errorf("after append: %q, %v", got, err)
	}

	info, err := fsys.Stat(ctx, "proj/src/main.txt")
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Name() != "main.txt" || info.Size() != 6 || info.IsDir() {
		t.Errorf("stat: name=%q size=%d dir=%v", info.Name(), info.Size(), info.IsDir())
	}
	if dir, err := fsys.Stat(ctx, "proj/src"); err != nil || !dir.IsDir() {
		t.Errorf("stat of a directory: %v, %v", dir, err)
	}
	if _, err := fsys.Stat(ctx, "proj/nope"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat of a missing path: %v", err)
	}

	if ok, err := fsys.Exists(ctx, "proj/src/main.txt"); err != nil || !ok {
		t.Errorf("Exists=%v, %v", ok, err)
	}
	if ok, err := fsys.Exists(ctx, "proj/nope"); err != nil || ok {
		t.Errorf("Exists(missing)=%v, %v", ok, err)
	}
	if err := fsys.Access(ctx, "proj/nope"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Access(missing)=%v", err)
	}

	if err := fsys.CopyFile(ctx, "proj/src/main.txt", "proj/copy.txt"); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Rename(ctx, "proj/copy.txt", "proj/moved.txt"); err != nil {
		t.Fatal(err)
	}
	if got, err := fsys.ReadFile(ctx, "proj/moved.txt"); err != nil || string(got) != "v1\nv2\n" {
		t.Errorf("after copy and rename: %q, %v", got, err)
	}
	if err := fsys.Truncate(ctx, "proj/moved.txt", 2); err != nil {
		t.Fatal(err)
	}
	if got, _ := fsys.ReadFile(ctx, "proj/moved.txt"); string(got) != "v1" {
		t.Errorf("after truncate: %q", got)
	}

	if err := fsys.Remove(ctx, "proj/moved.txt"); err != nil {
		t.Fatal(err)
	}
	if err := fsys.Remove(ctx, "proj/moved.txt"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("removing twice: %v, want fs.ErrNotExist", err)
	}
	if err := fsys.Rmdir(ctx, "proj"); err == nil {
		t.Error("Rmdir of a non-empty directory must fail")
	}
	if err := fsys.RemoveAll(ctx, "proj"); err != nil {
		t.Fatal(err)
	}
	if err := fsys.RemoveAll(ctx, "proj"); err != nil {
		t.Errorf("RemoveAll of a missing path must succeed: %v", err)
	}
	if ok, _ := fsys.Exists(ctx, "proj"); ok {
		t.Error("proj still exists after RemoveAll")
	}
}

func TestMockFileSystemReadDir(t *testing.T) {
	c := mockClient(t)
	// The mock answers `find -printf` with "name|type" whatever format is
	// asked for, because that is the one format the TypeScript SDK sends.
	// The Go SDK asks for size, permissions and mtime as well, which GNU
	// find provides and the mock does not.
	t.Skip("the mock hard-codes the TypeScript SDK's find output; see README.md")
	sb := mustCreate(t, c, sandbox.CreateParams{})
	ctx := mockCtx(t)
	err := sb.WriteFiles(ctx, []sandbox.File{
		{Path: "list/b.txt", Content: []byte("bb")},
		{Path: "list/a.txt", Content: []byte("a")},
		{Path: "list/sub/c.txt", Content: []byte("c")},
	})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := sb.FS().ReadDir(ctx, "list")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"a.txt", "b.txt", "sub"}) {
		t.Fatalf("names=%v", names)
	}
	if entries[0].IsDir() || !entries[2].IsDir() {
		t.Errorf("types: a.txt dir=%v, sub dir=%v", entries[0].IsDir(), entries[2].IsDir())
	}
	if info, err := entries[1].Info(); err != nil || info.Size() != 2 {
		t.Errorf("b.txt info: %v, %v", info, err)
	}
	if _, err := sb.FS().ReadDir(ctx, "list/missing"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("readdir of a missing directory: %v", err)
	}
}

func TestMockStopAndAutoResume(t *testing.T) {
	c := mockClient(t)
	name := uniqueName(t, "resume")
	resumed := 0
	sb := mustCreate(t, c, sandbox.CreateParams{
		Name:       name,
		Persistent: sandbox.PersistenceOn,
		OnResume:   func(ctx context.Context, sb *sandbox.Sandbox) error { resumed++; return nil },
	})
	ctx := mockCtx(t)

	if err := sb.WriteFiles(ctx, []sandbox.File{{Path: "kept.txt", Content: []byte("survives\n")}}); err != nil {
		t.Fatal(err)
	}
	first := sb.Session().ID()
	res, err := sb.Stop(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.Status != sandbox.StatusStopped && res.Session.Status != sandbox.StatusStopping {
		t.Errorf("status after stop=%q", res.Session.Status)
	}

	// A handle pinned to the stopped session refuses work.
	_, err = sb.Session().RunCommand(ctx, sandbox.RunCommandParams{Cmd: "true"})
	var apiErr *sandbox.APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("pinned session after stop: got %v, want an APIError", err)
	}

	// A passive fetch does not start it.
	passive, err := c.Get(ctx, sandbox.GetParams{Name: name, Resume: sandbox.Ptr(false)})
	if err != nil {
		t.Fatal(err)
	}
	if passive.Session().ID() != first {
		t.Errorf("a passive get started a new session: %s -> %s", first, passive.Session().ID())
	}

	// The sandbox handle resumes on the next operation and the file is there.
	out, exit := run(t, sb, "cat", "kept.txt")
	if out != "survives\n" || exit != 0 {
		t.Errorf("after resume: %q (exit %d)", out, exit)
	}
	if sb.Session().ID() == first {
		t.Error("the sandbox still points at the stopped session")
	}
	if resumed != 1 {
		t.Errorf("OnResume ran %d times, want 1", resumed)
	}
}

func TestMockSnapshots(t *testing.T) {
	c := mockClient(t)
	name := uniqueName(t, "snap")
	sb := mustCreate(t, c, sandbox.CreateParams{Name: name})
	ctx := mockCtx(t)

	if err := sb.WriteFiles(ctx, []sandbox.File{{Path: "state.txt", Content: []byte("captured\n")}}); err != nil {
		t.Fatal(err)
	}
	snap, err := sb.Snapshot(ctx, sandbox.SnapshotParams{Expiration: sandbox.Ptr(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	info := snap.Info()
	if snap.ID() == "" || info.Status != sandbox.SnapshotCreated {
		t.Fatalf("snapshot=%+v", info)
	}
	if info.ExpiresAt.IsZero() || time.Until(info.ExpiresAt) > 2*time.Hour || time.Until(info.ExpiresAt) < 30*time.Minute {
		t.Errorf("expiresAt=%v, want about an hour from now", info.ExpiresAt)
	}

	fetched, err := c.GetSnapshot(ctx, snap.ID())
	if err != nil || fetched.ID() != snap.ID() {
		t.Fatalf("GetSnapshot: %v, %v", fetched, err)
	}

	page, err := sb.ListSnapshots(ctx, sandbox.ListSnapshotsParams{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for s, err := range page.All(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		found = found || s.ID == snap.ID()
	}
	if !found {
		t.Errorf("snapshot %s not in the sandbox's listing", snap.ID())
	}

	restored := mustCreate(t, c, sandbox.CreateParams{Source: sandbox.SnapshotSource{SnapshotID: snap.ID()}})
	if out, exit := run(t, restored, "cat", "state.txt"); out != "captured\n" || exit != 0 {
		t.Errorf("restored sandbox: %q (exit %d)", out, exit)
	}

	if err := snap.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetSnapshot(ctx, snap.ID()); err == nil {
		if again, _ := c.GetSnapshot(ctx, snap.ID()); again != nil && again.Info().Status != sandbox.SnapshotDeleted {
			t.Errorf("snapshot still %q after delete", again.Info().Status)
		}
	}
}

func TestMockFork(t *testing.T) {
	c := mockClient(t)
	source := mustCreate(t, c, sandbox.CreateParams{
		Name:       uniqueName(t, "fork-src"),
		Persistent: sandbox.PersistenceOn,
		Env:        map[string]string{"INHERITED": "yes"},
	})
	ctx := mockCtx(t)
	if err := source.WriteFiles(ctx, []sandbox.File{{Path: "msg.txt", Content: []byte("source\n")}}); err != nil {
		t.Fatal(err)
	}
	// A fork starts from the source's current snapshot.
	if _, err := source.Snapshot(ctx, sandbox.SnapshotParams{}); err != nil {
		t.Fatal(err)
	}

	forkName := uniqueName(t, "fork-child")
	forked, err := c.Fork(ctx, sandbox.ForkParams{SourceSandbox: source.Name(), CreateParams: sandbox.CreateParams{Name: forkName}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { forked.Delete(context.Background(), sandbox.DeleteParams{}) })
	if forked.Name() != forkName {
		t.Errorf("fork name=%q", forked.Name())
	}
	if out, _ := run(t, forked, "cat", "msg.txt"); out != "source\n" {
		t.Errorf("the fork did not start with the source's files: %q", out)
	}
	if err := forked.WriteFiles(ctx, []sandbox.File{{Path: "msg.txt", Content: []byte("fork\n")}}); err != nil {
		t.Fatal(err)
	}
	if out, _ := run(t, source, "cat", "msg.txt"); out != "source\n" {
		t.Errorf("changing the fork changed the source: %q", out)
	}
}

func TestMockListGetUpdateDelete(t *testing.T) {
	c := mockClient(t)
	ctx := mockCtx(t)
	prefix := uniqueName(t, "list")
	var names []string
	for i := range 3 {
		name := fmt.Sprintf("%s-%d", prefix, i)
		names = append(names, name)
		mustCreate(t, c, sandbox.CreateParams{Name: name, Tags: map[string]string{"group": prefix}})
	}

	// The limit is honoured. The mock never returns a cursor, so walking
	// pages is covered by the unit tests only.
	limited, err := c.List(ctx, sandbox.ListParams{NamePrefix: prefix, Limit: 1, SortBy: "name", SortOrder: sandbox.SortAscending})
	if err != nil {
		t.Fatal(err)
	}
	if len(limited.Items) != 1 || limited.Items[0].Name != names[0] {
		t.Fatalf("limit 1: got %d items", len(limited.Items))
	}
	page, err := c.List(ctx, sandbox.ListParams{NamePrefix: prefix, SortBy: "name", SortOrder: sandbox.SortAscending})
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for info, err := range page.All(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		listed = append(listed, info.Name)
	}
	if !slices.Equal(listed, names) {
		t.Errorf("listed %v, want %v", listed, names)
	}

	tagged, err := c.List(ctx, sandbox.ListParams{Tags: map[string]string{"group": prefix}})
	if err != nil {
		t.Fatal(err)
	}
	if len(tagged.Items) != 3 {
		t.Errorf("tag filter matched %d sandboxes, want 3", len(tagged.Items))
	}

	sb, err := c.Get(ctx, sandbox.GetParams{Name: names[0]})
	if err != nil {
		t.Fatal(err)
	}
	err = sb.Update(ctx, sandbox.UpdateParams{
		Timeout: 20 * time.Minute,
		Tags:    map[string]string{"group": prefix, "updated": "yes"},
		VCPUs:   8,
	})
	if err != nil {
		t.Fatal(err)
	}
	if info := sb.Info(); info.Timeout != 20*time.Minute || info.Tags["updated"] != "yes" || info.VCPUs != 8 {
		t.Errorf("after update: timeout=%v tags=%v vcpus=%d", info.Timeout, info.Tags, info.VCPUs)
	}
	// The change is visible to a fresh fetch, not only on this handle.
	fresh, err := c.Get(ctx, sandbox.GetParams{Name: names[0]})
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Info().Tags["updated"] != "yes" {
		t.Errorf("update not persisted: %v", fresh.Info().Tags)
	}

	sessions, err := sb.ListSessions(ctx, sandbox.ListSessionsParams{})
	if err != nil || len(sessions.Items) == 0 {
		t.Errorf("ListSessions: %v, %v", sessions, err)
	}

	if err := sb.Delete(ctx, sandbox.DeleteParams{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, sandbox.GetParams{Name: names[0]}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("get after delete: %v, want fs.ErrNotExist", err)
	}
}

func TestMockGetOrCreate(t *testing.T) {
	c := mockClient(t)
	ctx := mockCtx(t)
	name := uniqueName(t, "goc")
	created := 0
	params := sandbox.GetOrCreateParams{
		CreateParams: sandbox.CreateParams{Name: name},
		OnCreate:     func(ctx context.Context, sb *sandbox.Sandbox) error { created++; return nil },
	}
	first, err := c.GetOrCreate(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { first.Delete(context.Background(), sandbox.DeleteParams{}) })
	second, err := c.GetOrCreate(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if created != 1 {
		t.Errorf("OnCreate ran %d times, want once", created)
	}
	if first.Name() != name || second.Name() != name || first.Session().ID() != second.Session().ID() {
		t.Errorf("first=%s/%s second=%s/%s", first.Name(), first.Session().ID(), second.Name(), second.Session().ID())
	}
}

func TestMockSessionOperations(t *testing.T) {
	c := mockClient(t)
	sb := mustCreate(t, c, sandbox.CreateParams{Timeout: 5 * time.Minute})
	ctx := mockCtx(t)

	before := sb.Session().Info().Timeout
	if err := sb.ExtendTimeout(ctx, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	if after := sb.Session().Info().Timeout; after != before+2*time.Minute {
		t.Errorf("timeout %v -> %v, want +2m", before, after)
	}

	got, err := sb.UpdateNetworkPolicy(ctx, sandbox.DenyAll())
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Mode != sandbox.NetworkDenyAll {
		t.Errorf("policy in effect=%+v, want deny-all", got)
	}
	got, err = sb.UpdateNetworkPolicy(ctx, &sandbox.NetworkPolicy{Allow: []string{"example.com", "*.vercel.com"}})
	if err != nil {
		t.Fatal(err)
	}
	// The mock reports any custom policy as a bare {"mode":"custom"}, so only
	// "no longer deny-all" can be checked here.
	if got == nil || got.Mode != "" {
		t.Errorf("policy in effect=%+v, want a custom policy", got)
	}
}

func TestMockUsers(t *testing.T) {
	c := mockClient(t)
	sb := mustCreate(t, c, sandbox.CreateParams{})
	ctx := mockCtx(t)

	def, err := sb.DefaultUser(ctx)
	if err != nil || def.Username == "" || def.Group == "" {
		t.Fatalf("default user=%+v err=%v", def, err)
	}

	alice, err := sb.CreateUser(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if alice.HomeDir() != "/home/alice" {
		t.Errorf("home=%q", alice.HomeDir())
	}
	// The mock tracks users and groups but runs every command as one
	// identity, so "whoami" and file ownership cannot be checked against it.
	if out, _ := run(t, alice, "pwd"); strings.TrimSpace(out) != "/home/alice" {
		t.Errorf("pwd=%q, want the user's home", out)
	}

	if _, err := sb.CreateUser(ctx, "alice"); !errors.Is(err, sandbox.ErrUserAlreadyExists) {
		t.Errorf("creating the same user twice: %v, want ErrUserAlreadyExists", err)
	}

	if err := alice.WriteFiles(ctx, []sandbox.File{{Path: "data/note.txt", Content: []byte("mine\n")}}); err != nil {
		t.Fatal(err)
	}
	if got, err := alice.ReadFileBytes(ctx, sandbox.ReadFileParams{Path: "data/note.txt"}); err != nil || string(got) != "mine\n" {
		t.Errorf("read as alice: %q, %v", got, err)
	}
	if got, err := sb.ReadFileBytes(ctx, sandbox.ReadFileParams{Path: "/home/alice/data/note.txt"}); err != nil || string(got) != "mine\n" {
		t.Errorf("the file should be in alice's home: %q, %v", got, err)
	}
	if _, err := alice.ReadFileBytes(ctx, sandbox.ReadFileParams{Path: "nope.txt"}); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing file as alice: %v", err)
	}

	group, err := sb.CreateGroup(ctx, "devs")
	if err != nil {
		t.Fatal(err)
	}
	if group.SharedDir != "/shared/devs" {
		t.Errorf("shared dir=%q", group.SharedDir)
	}
	if err := alice.AddToGroup(ctx, "devs"); err != nil {
		t.Fatal(err)
	}
	if err := sb.AddUserToGroup(ctx, "alice", "no-such-group"); err == nil {
		t.Error("adding to a group that does not exist must fail")
	}
	if err := alice.RemoveFromGroup(ctx, "devs"); err != nil {
		t.Fatal(err)
	}
}

func TestMockMissingThings(t *testing.T) {
	c := mockClient(t)
	ctx := mockCtx(t)
	_, err := c.Get(ctx, sandbox.GetParams{Name: uniqueName(t, "ghost")})
	var apiErr *sandbox.APIError
	if !errors.Is(err, fs.ErrNotExist) || !errors.As(err, &apiErr) || apiErr.StatusCode != 404 {
		t.Errorf("missing sandbox: %v", err)
	}
	if apiErr != nil && (apiErr.Code == "" || apiErr.Message == "") {
		t.Errorf("the error should carry the server's code and message: %+v", apiErr)
	}
	if _, err := c.GetSnapshot(ctx, "snap_does_not_exist"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing snapshot: %v", err)
	}
	sb := mustCreate(t, c, sandbox.CreateParams{})
	if _, err := sb.GetCommand(ctx, "cmd_does_not_exist"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing command: %v", err)
	}
}
