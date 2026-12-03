package sandbox

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These tests pin behaviour found wrong in review.

type blockingReader struct{ unblock chan struct{} }

func (b blockingReader) Read([]byte) (int, error) {
	<-b.unblock
	return 0, io.EOF
}

func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not return within %v", what, d)
	}
}

func TestWriteFilesReturnsOnDeadlineWhenReaderBlocks(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
	})
	reader := blockingReader{unblock: make(chan struct{})}
	defer close(reader.unblock)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	within(t, 5*time.Second, "WriteFiles", func() {
		err := testSandbox(c).WriteFiles(ctx, []File{{Path: "f", Reader: reader, Size: 10}})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("got %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestRunCommandReturnsWhenStdinFailsEvenIfCommandKeepsRunning(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/stdin"):
			stdinOK(w, 0)
		case strings.HasSuffix(r.URL.Path, "/kill"):
			// The process ignores the signal.
			writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", nil)})
		case strings.HasSuffix(r.URL.Path, "/cmd"):
			ndjson(w, map[string]any{"command": commandJSON("cmd_1", nil)})
			<-r.Context().Done()
		}
	})
	boom := errors.New("input source failed")
	within(t, 5*time.Second, "RunCommand", func() {
		_, err := testSandbox(c).RunCommand(ctxT(t), RunCommandParams{Cmd: "cat", Stdin: failingReader{boom}})
		if !errors.Is(err, boom) {
			t.Errorf("got %v, want the stdin failure", err)
		}
	})
}

func TestWaitReportsStdinFailureOnceThenTheResult(t *testing.T) {
	var waits atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/stdin"):
			stdinOK(w, 0)
		case strings.HasSuffix(r.URL.Path, "/cmd"):
			writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", nil)})
		case strings.HasSuffix(r.URL.Path, "/cmd/cmd_1"):
			if waits.Add(1) == 1 {
				<-r.Context().Done()
				return
			}
			writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", intp(137))})
		}
	})
	boom := errors.New("input source failed")
	cmd, err := testSandbox(c).StartCommand(ctxT(t), RunCommandParams{Cmd: "cat", Stdin: failingReader{boom}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.Wait(ctxT(t)); !errors.Is(err, boom) {
		t.Fatalf("first Wait: got %v, want the stdin failure", err)
	}
	fin, err := cmd.Wait(ctxT(t))
	if err != nil || fin.ExitCode != 137 {
		t.Fatalf("second Wait: fin=%+v err=%v; the exit code must still be obtainable", fin, err)
	}
}

func TestWaitRetriesWhenTheResponseBodyIsCutOff(t *testing.T) {
	var attempts atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			// Headers and a partial body, then the connection drops.
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "500")
			w.WriteHeader(200)
			w.Write([]byte(`{"command":`))
			w.(http.Flusher).Flush()
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			conn.Close()
			return
		}
		writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", intp(0))})
	})
	fin, err := testCommand(c).Wait(ctxT(t))
	if err != nil || fin.ExitCode != 0 {
		t.Fatalf("fin=%+v err=%v", fin, err)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts=%d, want 2", attempts.Load())
	}
}

func TestCutOffBodyIsStillAnAPIErrorWhenRetriesRunOut(t *testing.T) {
	var attempts atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Length", "500")
		w.WriteHeader(200)
		w.Write([]byte(`{"command":`))
		w.(http.Flusher).Flush()
		hj, _ := w.(http.Hijacker)
		conn, _, _ := hj.Hijack()
		conn.Close()
	})
	_, err := testCommand(c).Wait(ctxT(t))
	var ae *APIError
	if !errors.As(err, &ae) || !strings.HasPrefix(ae.Message, "Can't read response text") {
		t.Fatalf("got %v", err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("attempts=%d, want 3", attempts.Load())
	}
}

// Run with -race: OnStart hands the command to another goroutine that reads
// its output while RunCommand is finishing.
func TestOutputFromOnStartGoroutineDoesNotRace(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/logs") {
			ndjson(w, logRec("stdout", "out"))
			return
		}
		ndjson(w, map[string]any{"command": commandJSON("cmd_1", nil)}, logRec("stdout", "out"), map[string]any{"command": commandJSON("cmd_1", intp(0))})
	})
	got := make(chan string, 1)
	fin, err := testSandbox(c).RunCommand(ctxT(t), RunCommandParams{Cmd: "x", OnStart: func(cmd *Command) {
		go func() {
			out, _ := cmd.Stdout(ctxT(t))
			got <- out
		}()
	}})
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := fin.Stdout(ctxT(t)); out != "out" {
		t.Fatalf("stdout=%q", out)
	}
	if out := <-got; out != "out" {
		t.Fatalf("concurrent stdout=%q", out)
	}
}

func TestCloseStopsBackgroundCopying(t *testing.T) {
	logsClosed := make(chan struct{})
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/logs"):
			ndjson(w, logRec("stdout", "serving\n"))
			<-r.Context().Done()
			close(logsClosed)
		case strings.HasSuffix(r.URL.Path, "/cmd"):
			writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", nil)})
		}
	})
	var out syncBuffer
	cmd, err := testSandbox(c).StartCommand(ctxT(t), RunCommandParams{Cmd: "server", Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	for out.String() == "" {
		time.Sleep(time.Millisecond)
	}
	if err := cmd.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Close(); err != nil {
		t.Fatal("Close must be safe to call twice")
	}
	select {
	case <-logsClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("the log stream stayed open after Close")
	}
	// A command with nothing in the background closes cleanly too.
	if err := testCommand(c).Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSecondOutputCallHonoursItsOwnContext(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		ndjson(w, logRec("stdout", "a"))
		<-release
	})
	cmd := testCommand(c)
	first := make(chan string, 1)
	go func() {
		out, _ := cmd.Stdout(ctxT(t))
		first <- out
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	within(t, 5*time.Second, "the second Output call", func() {
		if _, err := cmd.Stdout(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("got %v, want context.DeadlineExceeded", err)
		}
	})
	close(release)
	if out := <-first; out != "a" {
		t.Fatalf("first reader got %q", out)
	}
	if calls.Load() != 1 {
		t.Fatalf("log requests=%d; a waiting reader must not open a second stream", calls.Load())
	}
}

func TestEmptyTransformIsNotAnAction(t *testing.T) {
	p := &NetworkPolicy{Rules: map[string][]NetworkPolicyRule{"a.com": {{Transform: []NetworkTransformer{}}}}}
	if err := p.Validate(); err == nil {
		t.Fatal("a rule whose transform list is empty would be sent with no action; it must be rejected")
	}
}

func TestEmptyRulesStillSendsAllow(t *testing.T) {
	p := &NetworkPolicy{Rules: map[string][]NetworkPolicyRule{}}
	if got := mustJSON(t, p); got != `{"allow":{}}` {
		t.Fatalf("got %s, want {\"allow\":{}}", got)
	}
}
