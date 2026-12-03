package sandbox

import (
	"context"
	"errors"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// resumeServer answers session calls for "sess_1" with 410 Gone and for the
// resumed session normally.
type resumeServer struct {
	resumes  atomic.Int32
	mkdirs   atomic.Int32
	cmdPosts atomic.Int32
	// gate, when set, blocks the resume request until closed.
	gate chan struct{}
	// goneCode and goneStatus describe how the stale session fails.
	goneStatus int
	goneCode   string
}

func (s *resumeServer) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status, code := s.goneStatus, s.goneCode
		if status == 0 {
			status, code = 410, "sandbox_stopped"
		}
		stale := strings.Contains(r.URL.Path, "/sessions/sess_1/")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes/box":
			if r.URL.Query().Get("resume") != "true" {
				t.Errorf("resume must be requested: %v", r.URL.Query())
			}
			s.resumes.Add(1)
			if s.gate != nil {
				<-s.gate
			}
			out := sandboxAndSession("box", "sess_2")
			out["resumed"] = true
			writeJSON(w, 200, out)
		case stale:
			apiErr(w, status, code, "session is gone")
		case strings.HasSuffix(r.URL.Path, "/fs/mkdir"):
			s.mkdirs.Add(1)
			writeJSON(w, 200, map[string]any{})
		case strings.HasSuffix(r.URL.Path, "/cmd"):
			s.cmdPosts.Add(1)
			ndjson(w, map[string]any{"command": commandJSON("cmd_1", nil)}, map[string]any{"command": commandJSON("cmd_1", intp(0))})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}
}

func TestStoppedSessionIsResumedOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{
		{"gone", 410, "sandbox_stopped"},
		{"stopping", 422, "sandbox_stopping"},
		{"snapshotting", 422, "sandbox_snapshotting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &resumeServer{goneStatus: tc.status, goneCode: tc.code}
			c := newTestClient(t, srv.handler(t))
			sb := testSandbox(c)
			var hook atomic.Int32
			sb.onResume = func(ctx context.Context, sb *Sandbox) error { hook.Add(1); return nil }

			if err := sb.MkDir(ctxT(t), "data"); err != nil {
				t.Fatal(err)
			}
			if srv.resumes.Load() != 1 || srv.mkdirs.Load() != 1 || hook.Load() != 1 {
				t.Fatalf("resumes=%d mkdirs=%d hook=%d", srv.resumes.Load(), srv.mkdirs.Load(), hook.Load())
			}
			if sb.Session().ID() != "sess_2" {
				t.Fatalf("session=%s, want the resumed one", sb.Session().ID())
			}
			fin, err := sb.RunCommand(ctxT(t), RunCommandParams{Cmd: "true"})
			if err != nil || fin.SessionID != "sess_2" {
				t.Fatalf("fin=%+v err=%v", fin, err)
			}
			if srv.resumes.Load() != 1 {
				t.Fatalf("a healthy session must not be resumed again: resumes=%d", srv.resumes.Load())
			}
		})
	}
}

func TestOtherErrorsDoNotResume(t *testing.T) {
	srv := &resumeServer{goneStatus: 422, goneCode: "something_else"}
	c := newTestClient(t, srv.handler(t))
	err := testSandbox(c).MkDir(ctxT(t), "data")
	if s, _, _ := apiErrorStatus(err); s != 422 || srv.resumes.Load() != 0 {
		t.Fatalf("err=%v resumes=%d", err, srv.resumes.Load())
	}
}

func TestFailureAfterResumeIsNotRetriedAgain(t *testing.T) {
	var resumes, mkdirs atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			resumes.Add(1)
			writeJSON(w, 200, sandboxAndSession("box", "sess_2"))
			return
		}
		mkdirs.Add(1)
		apiErr(w, 410, "sandbox_stopped", "still gone")
	})
	err := testSandbox(c).MkDir(ctxT(t), "data")
	if s, _, _ := apiErrorStatus(err); s != 410 {
		t.Fatalf("got %v, want the second failure returned", err)
	}
	if resumes.Load() != 1 || mkdirs.Load() != 2 {
		t.Fatalf("resumes=%d mkdirs=%d; want exactly one resume and one retry", resumes.Load(), mkdirs.Load())
	}
}

// Review focus 5: concurrent callers share one resume.
func TestConcurrentCallersShareOneResume(t *testing.T) {
	srv := &resumeServer{gate: make(chan struct{})}
	c := newTestClient(t, srv.handler(t))
	sb := testSandbox(c)

	const callers = 8
	var wg sync.WaitGroup
	errs := make([]error, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = sb.MkDir(ctxT(t), "data")
		}()
	}
	// Let every caller fail against the stale session and queue on the
	// resume before it is allowed to complete.
	for srv.resumes.Load() == 0 {
		runtime.Gosched()
	}
	close(srv.gate)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	// Callers that arrive after the resume finished see the new session and
	// need none; none may trigger a second one while the first is in flight.
	if got := srv.resumes.Load(); got != 1 {
		t.Fatalf("resumes=%d, want 1", got)
	}
	if got := srv.mkdirs.Load(); got != callers {
		t.Fatalf("mkdirs=%d, want %d", got, callers)
	}
}

func TestResumeFailureIsReturned(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			apiErr(w, 403, "forbidden", "cannot resume")
			return
		}
		apiErr(w, 410, "sandbox_stopped", "gone")
	})
	err := testSandbox(c).MkDir(ctxT(t), "data")
	if s, _, _ := apiErrorStatus(err); s != 403 {
		t.Fatalf("got %v, want the resume failure", err)
	}
}

func TestStartedCommandIsNotReplayed(t *testing.T) {
	var cmdPosts, resumes atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes/box":
			resumes.Add(1)
			writeJSON(w, 200, sandboxAndSession("box", "sess_2"))
		case strings.HasSuffix(r.URL.Path, "/cmd"):
			cmdPosts.Add(1)
			ndjson(w, map[string]any{"command": commandJSON("cmd_1", nil)})
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			conn.Close()
		default:
			// Logs and wait both report the session gone.
			apiErr(w, 410, "sandbox_stopped", "gone")
		}
	})
	_, err := testSandbox(c).RunCommand(ctxT(t), RunCommandParams{Cmd: "deploy"})
	if s, _, _ := apiErrorStatus(err); s != 410 {
		t.Fatalf("got %v, want the 410", err)
	}
	if cmdPosts.Load() != 1 || resumes.Load() != 0 {
		t.Fatalf("cmdPosts=%d resumes=%d; a command that started must not be run again", cmdPosts.Load(), resumes.Load())
	}
}

func TestSessionHandleNeverResumes(t *testing.T) {
	srv := &resumeServer{}
	c := newTestClient(t, srv.handler(t))
	err := testSandbox(c).Session().MkDir(ctxT(t), "data")
	if s, _, _ := apiErrorStatus(err); s != 410 || srv.resumes.Load() != 0 {
		t.Fatalf("err=%v resumes=%d", err, srv.resumes.Load())
	}
}

func TestOnResumeErrorIsReturned(t *testing.T) {
	srv := &resumeServer{}
	c := newTestClient(t, srv.handler(t))
	sb := testSandbox(c)
	boom := errors.New("hook failed")
	sb.onResume = func(ctx context.Context, sb *Sandbox) error { return boom }
	if err := sb.MkDir(ctxT(t), "data"); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}
