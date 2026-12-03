package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func intp(v int) *int { return &v }

func TestRunCommandStreamsOutputAndReturnsExitCode(t *testing.T) {
	var body map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/sandboxes/sessions/sess_1/cmd" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body = readBody(t, r)
		ndjson(w,
			map[string]any{"command": commandJSON("cmd_1", nil)},
			logRec("stdout", "hello "),
			logRec("stderr", "warn\n"),
			logRec("stdout", "world\n"),
			map[string]any{"command": commandJSON("cmd_1", intp(3))},
		)
	})
	sb := testSandbox(c)

	var stdout, stderr bytes.Buffer
	var order []string
	fin, err := sb.RunCommand(ctxT(t), RunCommandParams{
		Cmd: "echo", Args: []string{"hi"}, Cwd: "/tmp", Env: map[string]string{"A": "1"}, Sudo: true,
		Timeout: 30 * time.Second,
		Stdout:  writerFunc(func(p []byte) { order = append(order, "out"); stdout.Write(p) }),
		Stderr:  &stderr,
		OnStart: func(cmd *Command) { order = append(order, "start:"+cmd.ID) },
	})
	if err != nil {
		t.Fatal(err)
	}
	wantBody := map[string]any{
		"command": "echo", "args": []any{"hi"}, "cwd": "/tmp", "env": map[string]any{"A": "1"},
		"sudo": true, "wait": true, "logs": true, "timeout": 30000.0,
	}
	if !reflect.DeepEqual(body, wantBody) {
		t.Fatalf("body\n got %v\nwant %v", body, wantBody)
	}
	if fin.ExitCode != 3 {
		t.Fatalf("exit=%d, want 3 (a non-zero exit is a result, not an error)", fin.ExitCode)
	}
	if fin.Duration != 12*time.Millisecond || fin.ID != "cmd_1" || fin.SessionID != "sess_1" {
		t.Fatalf("finished=%+v", fin)
	}
	if stdout.String() != "hello world\n" || stderr.String() != "warn\n" {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if len(order) == 0 || order[0] != "start:cmd_1" {
		t.Fatalf("OnStart must run before any output: %v", order)
	}
	// Output is cached from the stream: no further request is made.
	if out, _ := fin.Stdout(ctxT(t)); out != "hello world\n" {
		t.Fatalf("Stdout()=%q", out)
	}
	if out, _ := fin.Stderr(ctxT(t)); out != "warn\n" {
		t.Fatalf("Stderr()=%q", out)
	}
}

type writerFunc func(p []byte)

func (f writerFunc) Write(p []byte) (int, error) { f(p); return len(p), nil }

func TestRunCommandMinimalBody(t *testing.T) {
	var body map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		body = readBody(t, r)
		ndjson(w, map[string]any{"command": commandJSON("cmd_1", nil)}, map[string]any{"command": commandJSON("cmd_1", intp(0))})
	})
	if _, err := testSandbox(c).RunCommand(ctxT(t), RunCommandParams{Cmd: "true"}); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"command": "true", "args": []any{}, "env": map[string]any{}, "sudo": false, "wait": true, "logs": true}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("got %v, want %v", body, want)
	}
}

func TestRunCommandRecoversFromDroppedStream(t *testing.T) {
	var cmdPosts atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cmd"):
			cmdPosts.Add(1)
			// Deliver part of the output, then drop the connection.
			ndjson(w, map[string]any{"command": commandJSON("cmd_1", nil)}, logRec("stdout", "abc"), logRec("stderr", "E1"))
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			conn.Close()
		case strings.HasSuffix(r.URL.Path, "/cmd/cmd_1/logs"):
			// The logs endpoint replays from the start.
			ndjson(w, logRec("stdout", "ab"), logRec("stdout", "cdef"), logRec("stderr", "E1E2"))
		case strings.HasSuffix(r.URL.Path, "/cmd/cmd_1"):
			if r.URL.Query().Get("wait") != "true" {
				t.Errorf("expected wait=true")
			}
			writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", intp(0))})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	var stdout, stderr bytes.Buffer
	fin, err := testSandbox(c).RunCommand(ctxT(t), RunCommandParams{Cmd: "x", Stdout: &stdout, Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "abcdef" || stderr.String() != "E1E2" {
		t.Fatalf("output was repeated or lost: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if fin.ExitCode != 0 {
		t.Fatalf("exit=%d", fin.ExitCode)
	}
	if cmdPosts.Load() != 1 {
		t.Fatalf("the command was started %d times; it must never be re-run", cmdPosts.Load())
	}
}

func TestRunCommandStreamErrorRecord(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		ndjson(w,
			map[string]any{"command": commandJSON("cmd_1", nil)},
			map[string]any{"stream": "error", "data": map[string]any{"code": "sandbox_stopped", "message": "the sandbox stopped"}},
		)
	})
	_, err := testSandbox(c).RunCommand(ctxT(t), RunCommandParams{Cmd: "x"})
	var se *StreamError
	if !errors.As(err, &se) || se.Code != "sandbox_stopped" || se.SessionID != "sess_1" {
		t.Fatalf("got %v, want a StreamError for sandbox_stopped", err)
	}
}

func TestRunCommandStartFailureIsAPIError(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { apiErr(w, 400, "bad_request", "no such command") })
	_, err := testSandbox(c).RunCommand(ctxT(t), RunCommandParams{Cmd: "x"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != 400 || !strings.Contains(ae.Message, "no such command") {
		t.Fatalf("got %v", err)
	}
}

func TestRunCommandRejectsAttachStdin(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { t.Error("no request expected") })
	if _, err := testSandbox(c).RunCommand(ctxT(t), RunCommandParams{Cmd: "cat", AttachStdin: true}); err == nil {
		t.Fatal("want an error")
	}
}

// Review focus 1: cancelling mid-stream returns promptly with the context's
// error.
func TestRunCommandContextCancelMidStream(t *testing.T) {
	started := make(chan struct{})
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		ndjson(w, map[string]any{"command": commandJSON("cmd_1", nil)}, logRec("stdout", "partial"))
		close(started)
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	done := make(chan error, 1)
	go func() {
		_, err := testSandbox(c).RunCommand(ctx, RunCommandParams{Cmd: "sleep"})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunCommand did not return after the context was cancelled")
	}
}

func logsHandler(t *testing.T, serve func(attempt int32, w http.ResponseWriter, r *http.Request)) (http.HandlerFunc, *atomic.Int32) {
	var attempts atomic.Int32
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/cmd/cmd_1/logs") {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			return
		}
		serve(attempts.Add(1), w, r)
	}, &attempts
}

func testCommand(c *Client) *Command {
	return newCommand(c, "sess_1", &wireCommand{ID: "cmd_1", Name: "x"})
}

func TestLogsReconnectsWithoutRepeatingOutput(t *testing.T) {
	h, attempts := logsHandler(t, func(attempt int32, w http.ResponseWriter, r *http.Request) {
		if attempt == 1 {
			ndjson(w, logRec("stdout", "one "), logRec("stderr", "e"))
			// End mid-record: an interrupted stream.
			w.Write([]byte(`{"stream":"stdout","da`))
			return
		}
		ndjson(w, logRec("stdout", "one two "), logRec("stderr", "e"), logRec("stdout", "three"))
	})
	c := newTestClient(t, h)
	var got []string
	for line, err := range testCommand(c).Logs(ctxT(t)) {
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(line.Stream)+":"+line.Data)
	}
	want := []string{"stdout:one ", "stderr:e", "stdout:two ", "stdout:three"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts=%d", attempts.Load())
	}
}

func TestLogsGivesUpAfterRepeatedDrops(t *testing.T) {
	h, attempts := logsHandler(t, func(attempt int32, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Write([]byte(`{"stream":"stdout","da`))
	})
	c := newTestClient(t, h)
	var last error
	for _, err := range testCommand(c).Logs(ctxT(t)) {
		last = err
	}
	if last == nil || !isConnError(last) {
		t.Fatalf("got %v, want the interruption reported", last)
	}
	if attempts.Load() != 3 {
		t.Fatalf("attempts=%d, want 3", attempts.Load())
	}
}

func TestLogsYieldsStreamError(t *testing.T) {
	h, _ := logsHandler(t, func(attempt int32, w http.ResponseWriter, r *http.Request) {
		ndjson(w, logRec("stdout", "a"), map[string]any{"stream": "error", "data": map[string]any{"code": "sandbox_stopped", "message": "stopped"}})
	})
	c := newTestClient(t, h)
	var lines []string
	var last error
	for line, err := range testCommand(c).Logs(ctxT(t)) {
		if err != nil {
			last = err
			continue
		}
		lines = append(lines, line.Data)
	}
	var se *StreamError
	if !errors.As(last, &se) || se.Code != "sandbox_stopped" || len(lines) != 1 {
		t.Fatalf("lines=%v err=%v", lines, last)
	}
}

// Review focus 2: breaking out of Logs closes the stream and leaves nothing
// running.
func TestLogsBreakClosesTheStream(t *testing.T) {
	closed := make(chan struct{})
	h, _ := logsHandler(t, func(attempt int32, w http.ResponseWriter, r *http.Request) {
		ndjson(w, logRec("stdout", "first"))
		<-r.Context().Done()
		close(closed)
	})
	c := newTestClient(t, h)
	before := runtime.NumGoroutine()
	for line, err := range testCommand(c).Logs(ctxT(t)) {
		if err != nil {
			t.Fatal(err)
		}
		if line.Data != "first" {
			t.Fatalf("line=%q", line.Data)
		}
		break
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the server never saw the connection close after break")
	}
	// Idle HTTP connection goroutines wind down asynchronously.
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+2 {
		t.Fatalf("goroutines grew from %d to %d after break", before, n)
	}
}

func TestLogsRejectsNonStreamResponse(t *testing.T) {
	h, _ := logsHandler(t, func(attempt int32, w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]any{}) })
	c := newTestClient(t, h)
	var last error
	for _, err := range testCommand(c).Logs(ctxT(t)) {
		last = err
	}
	var ae *APIError
	if !errors.As(last, &ae) || ae.Message != "Expected a stream of logs" {
		t.Fatalf("got %v", last)
	}
}

func TestOutputIsCachedAndRetriedAfterFailure(t *testing.T) {
	h, attempts := logsHandler(t, func(attempt int32, w http.ResponseWriter, r *http.Request) {
		if attempt == 1 {
			apiErr(w, 400, "bad", "not yet")
			return
		}
		ndjson(w, logRec("stdout", "o1"), logRec("stderr", "e1"), logRec("stdout", "o2"))
	})
	c := newTestClient(t, h)
	cmd := testCommand(c)
	if _, err := cmd.Output(ctxT(t), Both); err == nil {
		t.Fatal("want the first read to fail")
	}
	for stream, want := range map[OutputStream]string{Both: "o1e1o2", Stdout: "o1o2", Stderr: "e1"} {
		got, err := cmd.Output(ctxT(t), stream)
		if err != nil || got != want {
			t.Fatalf("%s: got %q, %v; want %q", stream, got, err, want)
		}
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts=%d; a failed read must not be cached and a good one must be", attempts.Load())
	}
}

func TestStartCommandWaitAndKill(t *testing.T) {
	var startBody, killBody map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cmd"):
			startBody = readBody(t, r)
			writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", nil)})
		case strings.HasSuffix(r.URL.Path, "/cmd/cmd_1/kill"):
			killBody = readBody(t, r)
			writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", nil)})
		case strings.HasSuffix(r.URL.Path, "/cmd/cmd_1/logs"):
			ndjson(w, logRec("stdout", "serving\n"), logRec("stderr", "oops\n"))
		case strings.HasSuffix(r.URL.Path, "/cmd/cmd_1"):
			writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", intp(143))})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	var stdout, stderr syncBuffer
	cmd, err := testSandbox(c).StartCommand(ctxT(t), RunCommandParams{Cmd: "server", AttachStdin: true, Stdout: &stdout, Stderr: &stderr})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"command": "server", "args": []any{}, "env": map[string]any{}, "sudo": false, "attachStdin": true}
	if !reflect.DeepEqual(startBody, want) {
		t.Fatalf("start body %v, want %v", startBody, want)
	}
	if err := cmd.Kill(ctxT(t), 0); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(killBody, map[string]any{"signal": 15.0}) {
		t.Fatalf("kill body %v, want SIGTERM (15) by default", killBody)
	}
	fin, err := cmd.Wait(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if fin.ExitCode != 143 {
		t.Fatalf("exit=%d", fin.ExitCode)
	}
	// Wait returns only after the background copy has drained the logs.
	if stdout.String() != "serving\n" || stderr.String() != "oops\n" {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// stdinServer emulates the stdin endpoint: it applies writes at the given
// offset, skipping bytes it already has.
type stdinServer struct {
	mu       sync.Mutex
	data     []byte
	closed   bool
	requests []map[string]any
	// fail is consulted before applying a request; a non-zero status is
	// returned instead.
	fail func(n int, applied func()) int
}

func (s *stdinServer) handle(t *testing.T, w http.ResponseWriter, r *http.Request) {
	body := readBody(t, r)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, body)
	apply := func() {
		if enc, ok := body["data"].(string); ok {
			chunk, _ := base64.StdEncoding.DecodeString(enc)
			off := len(s.data)
			if o, ok := body["offset"].(float64); ok {
				off = int(o)
			}
			if skip := len(s.data) - off; skip < len(chunk) && skip >= 0 {
				s.data = append(s.data, chunk[skip:]...)
			}
		}
		if c, _ := body["close"].(bool); c {
			s.closed = true
		}
	}
	if s.fail != nil {
		if status := s.fail(len(s.requests), apply); status != 0 {
			apiErr(w, status, "upstream", "failed")
			return
		}
	}
	apply()
	writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", nil), "bytesWritten": len(s.data)})
}

func (s *stdinServer) snapshot() (string, bool, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.data), s.closed, len(s.requests)
}

func TestWriteStdinTracksOffsets(t *testing.T) {
	srv := &stdinServer{}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/cmd/cmd_1/stdin") {
			t.Errorf("unexpected %s", r.URL.Path)
		}
		srv.handle(t, w, r)
	})
	cmd := testCommand(c)
	if err := cmd.WriteStdin(ctxT(t), []byte("hello ")); err != nil {
		t.Fatal(err)
	}
	if err := cmd.WriteStdin(ctxT(t), []byte("world")); err != nil {
		t.Fatal(err)
	}
	if err := cmd.WriteStdin(ctxT(t), nil); err != nil {
		t.Fatal(err)
	}
	if err := cmd.CloseStdin(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	data, closed, n := srv.snapshot()
	if data != "hello world" || !closed {
		t.Fatalf("data=%q closed=%v", data, closed)
	}
	// One probe for the starting offset, two writes, one close.
	if n != 4 {
		t.Fatalf("requests=%d, want 4", n)
	}
	offsets := []any{srv.requests[1]["offset"], srv.requests[2]["offset"], srv.requests[3]["offset"]}
	if !reflect.DeepEqual(offsets, []any{0.0, 6.0, 11.0}) {
		t.Fatalf("offsets=%v", offsets)
	}
	if _, hasData := srv.requests[0]["data"]; hasData || srv.requests[0]["offset"] != nil {
		t.Fatalf("the probe must carry neither data nor offset: %v", srv.requests[0])
	}
}

func TestWriteStdinRetryDoesNotDuplicateBytes(t *testing.T) {
	srv := &stdinServer{}
	// The second request (the first write) is applied, but its response is
	// lost to a 502; the retry must not write the bytes twice.
	srv.fail = func(n int, applied func()) int {
		if n == 2 {
			applied()
			return 502
		}
		return 0
	}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { srv.handle(t, w, r) })
	cmd := testCommand(c)
	if err := cmd.WriteStdin(ctxT(t), []byte("abc")); err != nil {
		t.Fatal(err)
	}
	if err := cmd.WriteStdin(ctxT(t), []byte("def")); err != nil {
		t.Fatal(err)
	}
	if data, _, _ := srv.snapshot(); data != "abcdef" {
		t.Fatalf("data=%q, want abcdef", data)
	}
}

func TestWriteStdinFailureLeavesUnknownState(t *testing.T) {
	srv := &stdinServer{}
	srv.fail = func(n int, applied func()) int {
		if n >= 2 {
			return 500
		}
		return 0
	}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { srv.handle(t, w, r) })
	cmd := testCommand(c)
	if err := cmd.WriteStdin(ctxT(t), []byte("abc")); err == nil {
		t.Fatal("want the write to fail")
	}
	err := cmd.WriteStdin(ctxT(t), []byte("def"))
	if err == nil || !strings.Contains(err.Error(), "unknown state") {
		t.Fatalf("got %v, want later writes refused", err)
	}
}

func TestWriteStdinRejectedBeforeWriteCanBeRetried(t *testing.T) {
	var n atomic.Int32
	srv := &stdinServer{}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 2 {
			apiErr(w, 400, "command_stdin_unavailable", "stdin is not attached")
			return
		}
		srv.handle(t, w, r)
	})
	cmd := testCommand(c)
	if err := cmd.WriteStdin(ctxT(t), []byte("abc")); err == nil {
		t.Fatal("want the first write to be rejected")
	}
	// A clean 4xx wrote nothing, so stdin is still usable.
	if err := cmd.WriteStdin(ctxT(t), []byte("abc")); err != nil {
		t.Fatalf("a write rejected before reaching stdin must not poison later writes: %v", err)
	}
}

func TestRunCommandPipesStdin(t *testing.T) {
	srv := &stdinServer{}
	release := make(chan struct{})
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/stdin"):
			srv.handle(t, w, r)
			if _, closed, _ := srv.snapshot(); closed {
				select {
				case <-release:
				default:
					close(release)
				}
			}
		case strings.HasSuffix(r.URL.Path, "/cmd"):
			body := readBody(t, r)
			if body["attachStdin"] != true {
				t.Errorf("attachStdin not requested: %v", body)
			}
			ndjson(w, map[string]any{"command": commandJSON("cmd_1", nil)})
			<-release // the command exits once it sees end of input
			ndjson(w, logRec("stdout", "3\n"), map[string]any{"command": commandJSON("cmd_1", intp(0))})
		}
	})
	fin, err := testSandbox(c).RunCommand(ctxT(t), RunCommandParams{Cmd: "wc", Args: []string{"-l"}, Stdin: strings.NewReader("a\nb\nc\n")})
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := fin.Stdout(ctxT(t)); out != "3\n" {
		t.Fatalf("stdout=%q", out)
	}
	if data, closed, _ := srv.snapshot(); data != "a\nb\nc\n" || !closed {
		t.Fatalf("stdin data=%q closed=%v", data, closed)
	}
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

func TestRunCommandKillsWhenStdinFails(t *testing.T) {
	killed := make(chan struct{})
	srv := &stdinServer{}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/stdin"):
			srv.handle(t, w, r)
		case strings.HasSuffix(r.URL.Path, "/kill"):
			close(killed)
			writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", nil)})
		case strings.HasSuffix(r.URL.Path, "/cmd"):
			ndjson(w, map[string]any{"command": commandJSON("cmd_1", nil)})
			<-killed
			ndjson(w, map[string]any{"command": commandJSON("cmd_1", intp(143))})
		}
	})
	boom := errors.New("disk on fire")
	_, err := testSandbox(c).RunCommand(ctxT(t), RunCommandParams{Cmd: "cat", Stdin: failingReader{boom}})
	if !errors.Is(err, boom) {
		t.Fatalf("got %v, want the stdin read error", err)
	}
}

func TestGetCommand(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v2/sandboxes/sessions/sess_1/cmd/cmd_7" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_7", nil)})
	})
	cmd, err := testSandbox(c).GetCommand(ctxT(t), "cmd_7")
	if err != nil {
		t.Fatal(err)
	}
	if cmd.ID != "cmd_7" || cmd.Name != "echo" || !cmd.StartedAt.Equal(time.UnixMilli(1700000002000)) {
		t.Fatalf("cmd=%+v", cmd)
	}
}

func TestWriterErrorIsReportedWithResult(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		ndjson(w, map[string]any{"command": commandJSON("cmd_1", nil)}, logRec("stdout", "x"), map[string]any{"command": commandJSON("cmd_1", intp(0))})
	})
	fin, err := testSandbox(c).RunCommand(ctxT(t), RunCommandParams{Cmd: "x", Stdout: errWriter{}})
	if !errors.Is(err, io.ErrClosedPipe) || fin == nil {
		t.Fatalf("fin=%v err=%v; want the result and the write error", fin, err)
	}
}

type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
