package sandbox

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func stdinClient(t *testing.T, h func(n int32, body map[string]any, w http.ResponseWriter)) (*Client, *atomic.Int32) {
	var n atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/stdin") {
			t.Errorf("unexpected %s", r.URL.Path)
		}
		h(n.Add(1), readBody(t, r), w)
	})
	return c, &n
}

func stdinOK(w http.ResponseWriter, written int) {
	writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", nil), "bytesWritten": written})
}

func TestStdinRateLimitIsRetried(t *testing.T) {
	c, n := stdinClient(t, func(n int32, body map[string]any, w http.ResponseWriter) {
		if n == 1 {
			w.Header().Set("Retry-After", "2")
			apiErr(w, 429, "rate_limited", "slow")
			return
		}
		stdinOK(w, 3)
	})
	var slept []time.Duration
	c.t.sleep = func(ctx context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	// Without an offset a data write is not resendable, yet a 429 never
	// reached stdin, so it is still retried.
	written, maybe, err := c.writeCommandStdin(ctxT(t), "sess_1", "cmd_1", []byte("abc"), nil, false)
	if err != nil || written == nil || *written != 3 || maybe {
		t.Fatalf("written=%v maybe=%v err=%v", written, maybe, err)
	}
	if n.Load() != 2 || len(slept) != 1 || slept[0] != 2*time.Second {
		t.Fatalf("attempts=%d slept=%v", n.Load(), slept)
	}
}

func TestStdinLongRateLimitIsReturned(t *testing.T) {
	c, n := stdinClient(t, func(n int32, body map[string]any, w http.ResponseWriter) {
		w.Header().Set("Retry-After", "60")
		apiErr(w, 429, "rate_limited", "slow")
	})
	_, _, err := c.writeCommandStdin(ctxT(t), "sess_1", "cmd_1", []byte("abc"), Ptr(int64(0)), false)
	if s, _, _ := apiErrorStatus(err); s != 429 || n.Load() != 1 {
		t.Fatalf("err=%v attempts=%d", err, n.Load())
	}
}

func TestStdinWithoutOffsetIsNotResentOnGatewayErrors(t *testing.T) {
	c, n := stdinClient(t, func(n int32, body map[string]any, w http.ResponseWriter) { apiErr(w, 502, "bad_gateway", "x") })
	_, _, err := c.writeCommandStdin(ctxT(t), "sess_1", "cmd_1", []byte("abc"), nil, false)
	if s, _, _ := apiErrorStatus(err); s != 502 {
		t.Fatalf("got %v", err)
	}
	if n.Load() != 1 {
		t.Fatalf("attempts=%d; a write that may have landed must not be blindly resent", n.Load())
	}
}

func TestStdinGatewayErrorsExhaustRetries(t *testing.T) {
	c, n := stdinClient(t, func(n int32, body map[string]any, w http.ResponseWriter) { apiErr(w, 503, "unavailable", "x") })
	_, maybe, err := c.writeCommandStdin(ctxT(t), "sess_1", "cmd_1", []byte("abc"), Ptr(int64(0)), false)
	if s, _, _ := apiErrorStatus(err); s != 503 || !maybe {
		t.Fatalf("err=%v maybe=%v; want the 503 flagged as possibly applied", err, maybe)
	}
	if n.Load() != stdinMaxRetries+1 {
		t.Fatalf("attempts=%d, want %d", n.Load(), stdinMaxRetries+1)
	}
}

func TestStdinTimeoutContinuesWhileProgressIsReported(t *testing.T) {
	c, n := stdinClient(t, func(n int32, body map[string]any, w http.ResponseWriter) {
		switch n {
		case 1:
			writeJSON(w, 504, map[string]any{"error": map[string]any{"code": "timeout", "bytesWritten": 2}})
		case 2:
			writeJSON(w, 504, map[string]any{"error": map[string]any{"code": "timeout", "bytesWritten": 5}})
		default:
			stdinOK(w, 8)
		}
	})
	written, _, err := c.writeCommandStdin(ctxT(t), "sess_1", "cmd_1", []byte("abcdefgh"), Ptr(int64(0)), false)
	if err != nil || *written != 8 || n.Load() != 3 {
		t.Fatalf("written=%v err=%v attempts=%d", written, err, n.Load())
	}
}

func TestStdinTimeoutGivesUpWhenStalled(t *testing.T) {
	c, n := stdinClient(t, func(n int32, body map[string]any, w http.ResponseWriter) {
		writeJSON(w, 504, map[string]any{"error": map[string]any{"code": "timeout", "message": "stuck", "bytesWritten": 0}})
	})
	_, maybe, err := c.writeCommandStdin(ctxT(t), "sess_1", "cmd_1", []byte("abc"), Ptr(int64(0)), false)
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != 504 || !maybe || !strings.Contains(ae.Message, "stuck") {
		t.Fatalf("err=%v maybe=%v", err, maybe)
	}
	if n.Load() != stdinMaxStalledTimeouts {
		t.Fatalf("attempts=%d, want %d", n.Load(), stdinMaxStalledTimeouts)
	}
}

func TestStdinLostCloseResponseIsSuccess(t *testing.T) {
	c, n := stdinClient(t, func(n int32, body map[string]any, w http.ResponseWriter) {
		if n == 1 {
			apiErr(w, 502, "bad_gateway", "lost") // the close was applied, the answer lost
			return
		}
		apiErr(w, 404, "not_found", "command exited")
	})
	_, _, err := c.writeCommandStdin(ctxT(t), "sess_1", "cmd_1", nil, Ptr(int64(4)), true)
	if err != nil || n.Load() != 2 {
		t.Fatalf("err=%v attempts=%d; a 404 after a possibly-applied close means it worked", err, n.Load())
	}
}

func TestStdinNotFoundOnFirstAttemptIsAnError(t *testing.T) {
	c, _ := stdinClient(t, func(n int32, body map[string]any, w http.ResponseWriter) {
		apiErr(w, 404, "not_found", "no such command")
	})
	_, maybe, err := c.writeCommandStdin(ctxT(t), "sess_1", "cmd_1", nil, Ptr(int64(0)), true)
	if s, _, _ := apiErrorStatus(err); s != 404 || maybe {
		t.Fatalf("err=%v maybe=%v", err, maybe)
	}
}

func TestStdinProbeMustReportBytes(t *testing.T) {
	c, _ := stdinClient(t, func(n int32, body map[string]any, w http.ResponseWriter) {
		writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", nil)})
	})
	err := testCommand(c).WriteStdin(ctxT(t), []byte("abc"))
	if err == nil || !strings.Contains(err.Error(), "did not report") {
		t.Fatalf("got %v", err)
	}
}

func TestStdinLargeWriteIsChunked(t *testing.T) {
	var sizes []int
	total := 0
	c, _ := stdinClient(t, func(n int32, body map[string]any, w http.ResponseWriter) {
		if enc, ok := body["data"].(string); ok {
			size := len(enc) / 4 * 3
			if strings.HasSuffix(enc, "==") {
				size -= 2
			} else if strings.HasSuffix(enc, "=") {
				size--
			}
			sizes = append(sizes, size)
			if int(body["offset"].(float64)) != total {
				t.Errorf("chunk offset=%v, want %d", body["offset"], total)
			}
			total += size
		}
		stdinOK(w, total)
	})
	data := make([]byte, stdinChunkBytes*2+100)
	if err := testCommand(c).WriteStdin(ctxT(t), data); err != nil {
		t.Fatal(err)
	}
	if len(sizes) != 3 || sizes[0] != stdinChunkBytes || sizes[1] != stdinChunkBytes || sizes[2] != 100 {
		t.Fatalf("chunk sizes=%v", sizes)
	}
}

func TestStdinWriteHonoursCancelledContext(t *testing.T) {
	c, n := stdinClient(t, func(n int32, body map[string]any, w http.ResponseWriter) { stdinOK(w, 0) })
	cmd := testCommand(c)
	// Hold the turn so the write has to wait for it.
	release, err := cmd.acquireStdin(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := cmd.WriteStdin(ctx, []byte("abc")); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if err := cmd.CloseStdin(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	if n.Load() != 0 {
		t.Fatalf("requests=%d, want none", n.Load())
	}
}

func TestWaitFailsWhenStdinCopyFails(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/stdin"):
			stdinOK(w, 0)
		case strings.HasSuffix(r.URL.Path, "/cmd"):
			writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", nil)})
		case strings.HasSuffix(r.URL.Path, "/cmd/cmd_1"):
			<-r.Context().Done() // the command never exits on its own
		}
	})
	boom := errors.New("input source failed")
	cmd, err := testSandbox(c).StartCommand(ctxT(t), RunCommandParams{Cmd: "cat", Stdin: failingReader{boom}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := cmd.Wait(ctxT(t))
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, boom) {
			t.Fatalf("got %v, want the stdin failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait kept blocking after the stdin copy failed")
	}
}

func TestWaitWithStdinCompletes(t *testing.T) {
	srv := &stdinServer{}
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/stdin"):
			srv.handle(t, w, r)
		case strings.HasSuffix(r.URL.Path, "/cmd"):
			writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", nil)})
		case strings.HasSuffix(r.URL.Path, "/cmd/cmd_1"):
			for {
				if _, closed, _ := srv.snapshot(); closed {
					break
				}
				time.Sleep(time.Millisecond)
			}
			writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_1", intp(0))})
		}
	})
	cmd, err := testSandbox(c).StartCommand(ctxT(t), RunCommandParams{Cmd: "cat", Stdin: strings.NewReader("payload")})
	if err != nil {
		t.Fatal(err)
	}
	fin, err := cmd.Wait(ctxT(t))
	if err != nil || fin.ExitCode != 0 {
		t.Fatalf("fin=%+v err=%v", fin, err)
	}
	if data, closed, _ := srv.snapshot(); data != "payload" || !closed {
		t.Fatalf("data=%q closed=%v", data, closed)
	}
}

func TestWaitHonoursCancelledContext(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { t.Error("no request expected") })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := testCommand(c).Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestStartCommandRejectsOnStart(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { t.Error("no request expected") })
	if _, err := testSandbox(c).StartCommand(ctxT(t), RunCommandParams{Cmd: "x", OnStart: func(*Command) {}}); err == nil {
		t.Fatal("want an error")
	}
}

func TestOutputRejectsUnknownStream(t *testing.T) {
	h, _ := logsHandler(t, func(attempt int32, w http.ResponseWriter, r *http.Request) { ndjson(w, logRec("stdout", "x")) })
	c := newTestClient(t, h)
	if _, err := testCommand(c).Output(ctxT(t), "stdlog"); err == nil {
		t.Fatal("want an error")
	}
}
