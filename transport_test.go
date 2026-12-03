package sandbox

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetriesServerErrorsThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			apiErr(w, 503, "unavailable", "try later")
			return
		}
		writeJSON(w, 200, map[string]any{"snapshot": map[string]any{"id": "snap_1"}})
	})
	snap, err := c.GetSnapshot(ctxT(t), "snap_1")
	if err != nil {
		t.Fatal(err)
	}
	if snap.ID() != "snap_1" || calls.Load() != 3 {
		t.Fatalf("id=%q calls=%d, want snap_1 after 3 calls", snap.ID(), calls.Load())
	}
}

func TestRetriesExhaustedReturnsAPIError(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		apiErr(w, 500, "internal", "boom")
	})
	_, err := c.GetSnapshot(ctxT(t), "snap_1")
	var ae *APIError
	if !errors.As(err, &ae) {
		t.Fatalf("got %v, want *APIError", err)
	}
	if ae.StatusCode != 500 || ae.Code != "internal" || ae.Message != "Status code 500 is not ok: boom" {
		t.Fatalf("unexpected error %+v", ae)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls=%d, want 3 (one attempt and two retries)", calls.Load())
	}
}

func TestClientErrorsAreNotRetried(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		apiErr(w, 404, "not_found", "no such snapshot")
	})
	_, err := c.GetSnapshot(ctxT(t), "snap_1")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v, want an error matching fs.ErrNotExist", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d, want 1", calls.Load())
	}
}

func TestRateLimitHonoursRetryAfter(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "3")
			apiErr(w, 429, "rate_limited", "slow down")
			return
		}
		writeJSON(w, 200, map[string]any{"snapshot": map[string]any{"id": "snap_1"}})
	})
	var mu sync.Mutex
	var slept []time.Duration
	c.t.sleep = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		slept = append(slept, d)
		mu.Unlock()
		return nil
	}
	if _, err := c.GetSnapshot(ctxT(t), "snap_1"); err != nil {
		t.Fatal(err)
	}
	if len(slept) == 0 || slept[0] != 3*time.Second {
		t.Fatalf("slept %v, want the first wait to be the 3s Retry-After", slept)
	}
}

func TestRateLimitWithLongRetryAfterReturnsAtOnce(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "30")
		apiErr(w, 429, "rate_limited", "slow down")
	})
	_, err := c.GetSnapshot(ctxT(t), "snap_1")
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != 429 {
		t.Fatalf("got %v, want a 429 APIError", err)
	}
	if ae.Header.Get("Retry-After") != "30" {
		t.Fatalf("Retry-After header not exposed on the error")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d, want 1", calls.Load())
	}
}

func TestContextCancelledDuringBackoff(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { apiErr(w, 503, "x", "y") })
	ctx, cancel := context.WithCancel(context.Background())
	c.t.sleep = func(ctx context.Context, d time.Duration) error {
		cancel()
		return ctx.Err()
	}
	_, err := c.GetSnapshot(ctx, "snap_1")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

func TestNetworkErrorsAreRetried(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			conn.Close()
			return
		}
		writeJSON(w, 200, map[string]any{"snapshot": map[string]any{"id": "snap_1"}})
	})
	if _, err := c.GetSnapshot(ctxT(t), "snap_1"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d, want 2", calls.Load())
	}
}

func TestRequestCarriesTeamAuthAndUserAgent(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("teamId"); got != "team_1" {
			t.Errorf("teamId=%q", got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization=%q", got)
		}
		ua := r.Header.Get("User-Agent")
		if !strings.HasPrefix(ua, "vercel-sandbox-go/"+Version+" (Go/"+runtime.Version()+";") {
			t.Errorf("User-Agent=%q", ua)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type=%q", got)
		}
		writeJSON(w, 200, map[string]any{"snapshot": map[string]any{"id": "snap_1"}})
	})
	if _, err := c.GetSnapshot(ctxT(t), "snap_1"); err != nil {
		t.Fatal(err)
	}
}

func TestAuthHeadersReplaceBearerToken(t *testing.T) {
	srvCalls := 0
	h := func(w http.ResponseWriter, r *http.Request) {
		srvCalls++
		if r.Header.Get("Authorization") != "" {
			t.Errorf("Authorization should not be sent, got %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("DPoP") != "proof" {
			t.Errorf("DPoP=%q", r.Header.Get("DPoP"))
		}
		writeJSON(w, 200, map[string]any{"snapshot": map[string]any{"id": "snap_1"}})
	}
	base := newTestClient(t, h)
	c, err := NewClient(ClientOptions{
		Credentials: &Credentials{TeamID: "team_1", ProjectID: "prj_1"},
		BaseURL:     base.t.baseURL,
		AuthHeaders: func(ctx context.Context, req *http.Request) (http.Header, error) {
			return http.Header{"DPoP": {"proof"}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetSnapshot(ctxT(t), "snap_1"); err != nil {
		t.Fatal(err)
	}
	if srvCalls != 1 {
		t.Fatalf("calls=%d", srvCalls)
	}
}

func TestAPIErrorNamesTheSessionOrSandbox(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { apiErr(w, 400, "bad", "nope") })
	sb := testSandbox(c)

	err := sb.Session().MkDir(ctxT(t), "x")
	var ae *APIError
	if !errors.As(err, &ae) || ae.SessionID != "sess_1" || ae.SandboxName != "" {
		t.Fatalf("session call: got %+v", ae)
	}
	err = sb.Delete(ctxT(t), DeleteParams{})
	if !errors.As(err, &ae) || ae.SandboxName != "box" || ae.SessionID != "" {
		t.Fatalf("sandbox call: got %+v", ae)
	}
}

func TestRequestTimeoutAppliesPerAttempt(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	c.t.requestTimeout = 20 * time.Millisecond
	start := time.Now()
	_, err := c.GetSnapshot(context.Background(), "snap_1")
	if err == nil {
		t.Fatal("want an error")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("took %v; the per-attempt timeout did not apply", time.Since(start))
	}
}
