package sandbox

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// clearCredentialEnv removes every variable credential resolution reads.
func clearCredentialEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"VERCEL_OIDC_TOKEN", "VERCEL_TOKEN", "VERCEL_ORG_ID", "VERCEL_TEAM_ID", "VERCEL_PROJECT_ID"} {
		t.Setenv(k, "")
	}
}

func TestDefaultClientIsBuiltFromTheEnvironment(t *testing.T) {
	clearCredentialEnv(t)
	SetDefaultClient(nil)
	t.Cleanup(func() { SetDefaultClient(nil) })

	if _, err := DefaultClient(); !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("got %v, want ErrNoCredentials", err)
	}
	// Every package-level function reports the same thing.
	calls := map[string]func() error{
		"Create":        func() error { _, err := Create(ctxT(t), CreateParams{}); return err },
		"Get":           func() error { _, err := Get(ctxT(t), GetParams{Name: "x"}); return err },
		"GetOrCreate":   func() error { _, err := GetOrCreate(ctxT(t), GetOrCreateParams{}); return err },
		"Fork":          func() error { _, err := Fork(ctxT(t), ForkParams{SourceSandbox: "x"}); return err },
		"List":          func() error { _, err := List(ctxT(t), ListParams{}); return err },
		"GetSnapshot":   func() error { _, err := GetSnapshot(ctxT(t), "s"); return err },
		"ListSnapshots": func() error { _, err := ListSnapshots(ctxT(t), ListSnapshotsParams{}); return err },
		"SnapshotTree":  func() error { _, err := SnapshotTree(ctxT(t), SnapshotTreeParams{SnapshotID: "s"}); return err },
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrNoCredentials) {
			t.Errorf("%s: got %v, want ErrNoCredentials", name, err)
		}
	}

	// A failure is not cached: credentials added later are picked up.
	t.Setenv("VERCEL_TOKEN", "pat")
	t.Setenv("VERCEL_TEAM_ID", "team_env")
	t.Setenv("VERCEL_PROJECT_ID", "prj_env")
	c, err := DefaultClient()
	if err != nil {
		t.Fatal(err)
	}
	if c.ProjectID() != "prj_env" {
		t.Fatalf("project=%q", c.ProjectID())
	}
	if again, _ := DefaultClient(); again != c {
		t.Fatal("the default client should be built once and reused")
	}
}

func TestPackageFunctionsUseTheDefaultClient(t *testing.T) {
	var seq []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		seq = append(seq, r.Method+" "+r.URL.Path)
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/sandboxes/snapshots/tree"):
			writeJSON(w, 200, map[string]any{"snapshots": []any{}, "pagination": map[string]any{"next": nil}})
		case r.URL.Path == "/v2/sandboxes/snapshots":
			writeJSON(w, 200, map[string]any{"snapshots": []any{}, "pagination": map[string]any{"next": nil}})
		case strings.HasPrefix(r.URL.Path, "/v2/sandboxes/snapshots/"):
			writeJSON(w, 200, map[string]any{"snapshot": snapshotJSON("snap_1")})
		case r.URL.Path == "/v2/sandboxes":
			writeJSON(w, 200, map[string]any{"sandboxes": []any{}, "pagination": map[string]any{"next": nil}})
		default:
			writeJSON(w, 200, sandboxAndSession("box", "sess_1"))
		}
	})
	SetDefaultClient(c)
	t.Cleanup(func() { SetDefaultClient(nil) })

	steps := []func() error{
		func() error { _, err := Create(ctxT(t), CreateParams{}); return err },
		func() error { _, err := Get(ctxT(t), GetParams{Name: "box"}); return err },
		func() error {
			_, err := GetOrCreate(ctxT(t), GetOrCreateParams{CreateParams: CreateParams{Name: "box"}})
			return err
		},
		func() error { _, err := Fork(ctxT(t), ForkParams{SourceSandbox: "box"}); return err },
		func() error { _, err := List(ctxT(t), ListParams{}); return err },
		func() error { _, err := GetSnapshot(ctxT(t), "snap_1"); return err },
		func() error { _, err := ListSnapshots(ctxT(t), ListSnapshotsParams{}); return err },
		func() error { _, err := SnapshotTree(ctxT(t), SnapshotTreeParams{SnapshotID: "snap_1"}); return err },
	}
	for i, step := range steps {
		if err := step(); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	want := []string{
		"POST /v3/sandboxes",
		"GET /v2/sandboxes/box",
		"GET /v2/sandboxes/box",
		"POST /v2/sandboxes/box/fork",
		"GET /v2/sandboxes",
		"GET /v2/sandboxes/snapshots/snap_1",
		"GET /v2/sandboxes/snapshots",
		"GET /v2/sandboxes/snapshots/tree",
	}
	if !reflect.DeepEqual(seq, want) {
		t.Fatalf("requests\n got %v\nwant %v", seq, want)
	}
}

func TestNewClientDefaults(t *testing.T) {
	clearCredentialEnv(t)
	c, err := NewClient(ClientOptions{Credentials: &Credentials{Token: "t", TeamID: "team", ProjectID: "prj"}, BaseURL: "https://example.test/"})
	if err != nil {
		t.Fatal(err)
	}
	if c.t.baseURL != "https://example.test" {
		t.Fatalf("a trailing slash must be trimmed: %q", c.t.baseURL)
	}
	c, _ = NewClient(ClientOptions{Credentials: &Credentials{Token: "t", TeamID: "team", ProjectID: "prj"}})
	if c.t.baseURL != "https://api.vercel.com" {
		t.Fatalf("default base URL=%q", c.t.baseURL)
	}
	if c.t.hc.Timeout != 0 {
		t.Fatal("the default HTTP client must have no overall timeout; streams are long-lived")
	}
}

func TestOIDCTokenSetsTeamOnRequests(t *testing.T) {
	clearCredentialEnv(t)
	token := jwt(t, map[string]any{"owner_id": "team_from_jwt", "project_id": "prj_from_jwt", "exp": 4102444800})
	t.Setenv("VERCEL_OIDC_TOKEN", token)
	var team, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		team, auth = r.URL.Query().Get("teamId"), r.Header.Get("Authorization")
		writeJSON(w, 200, map[string]any{"snapshot": snapshotJSON("snap_1")})
	}))
	defer srv.Close()
	c, err := NewClient(ClientOptions{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetSnapshot(ctxT(t), "snap_1"); err != nil {
		t.Fatal(err)
	}
	if team != "team_from_jwt" || auth != "Bearer "+token || c.ProjectID() != "prj_from_jwt" {
		t.Fatalf("team=%q project=%q", team, c.ProjectID())
	}
}

func TestSourcesOnTheWire(t *testing.T) {
	tests := []struct {
		src  Source
		want string
	}{
		{GitSource{URL: "https://g/r.git"}, `{"type":"git","url":"https://g/r.git"}`},
		{GitSource{URL: "https://g/r.git", Depth: 5, Revision: "v1"}, `{"depth":5,"revision":"v1","type":"git","url":"https://g/r.git"}`},
		{TarballSource{URL: "https://x/a.tgz"}, `{"type":"tarball","url":"https://x/a.tgz"}`},
		{SnapshotSource{SnapshotID: "snap_1"}, `{"snapshotId":"snap_1","type":"snapshot"}`},
	}
	for _, tt := range tests {
		if got := mustJSON(t, tt.src.sourceWire()); got != tt.want {
			t.Errorf("got %s, want %s", got, tt.want)
		}
	}
}

func TestErrorStrings(t *testing.T) {
	if got := (&APIError{StatusCode: 502}).Error(); got != "sandbox: status code 502" {
		t.Errorf("got %q", got)
	}
	if got := (&APIError{StatusCode: 404, Message: "Status code 404 is not ok: gone"}).Error(); got != "sandbox: Status code 404 is not ok: gone" {
		t.Errorf("got %q", got)
	}
	if got := (&StreamError{Code: "c", Message: "m"}).Error(); got != "sandbox: stream error c: m" {
		t.Errorf("got %q", got)
	}
	inner := io.ErrUnexpectedEOF
	ce := &connError{err: inner}
	if !errors.Is(ce, inner) || !strings.Contains(ce.Error(), "interrupted") {
		t.Errorf("connError=%v", ce)
	}
}

func TestUnparseableSuccessBodyIsAPIError(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "<html>gateway</html>")
	})
	_, err := c.GetSnapshot(ctxT(t), "snap_1")
	var ae *APIError
	if !errors.As(err, &ae) || !strings.HasPrefix(ae.Message, "Can't parse JSON") || string(ae.Body) != "<html>gateway</html>" {
		t.Fatalf("got %v", err)
	}
}

func TestSessionHandleDirectOperations(t *testing.T) {
	store := map[string]string{"a.txt": "alpha"}
	var stopped bool
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/fs/read"):
			fileServer(t, store)(w, r)
		case strings.HasSuffix(r.URL.Path, "/stop"):
			stopped = true
			writeJSON(w, 200, map[string]any{"session": sessionJSON("sess_1")})
		case strings.HasSuffix(r.URL.Path, "/cmd"):
			ndjson(w, map[string]any{"command": commandJSON("cmd_1", nil)}, logRec("stdout", "ok"), map[string]any{"command": commandJSON("cmd_1", intp(0))})
		}
	})
	sb := testSandbox(c)
	s := sb.Session()

	if got := s.Routes(); len(got) != 1 || got[0].Port != 3000 {
		t.Fatalf("routes=%+v", got)
	}
	if got := sb.Routes(); len(got) != 1 {
		t.Fatalf("sandbox routes=%+v", got)
	}
	if data, err := s.ReadFileBytes(ctxT(t), ReadFileParams{Path: "a.txt"}); err != nil || string(data) != "alpha" {
		t.Fatalf("got %q, %v", data, err)
	}
	dst := filepath.Join(t.TempDir(), "a.txt")
	if _, err := s.DownloadFile(ctxT(t), ReadFileParams{Path: "a.txt"}, dst, DownloadOptions{}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(dst); string(data) != "alpha" {
		t.Fatalf("downloaded %q", data)
	}
	fin, err := s.RunCommand(ctxT(t), RunCommandParams{Cmd: "x"})
	if err != nil || fin.ExitCode != 0 {
		t.Fatalf("fin=%+v err=%v", fin, err)
	}
	res, err := s.Stop(ctxT(t))
	if err != nil || !stopped || res.Sandbox != nil || res.Snapshot != nil {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if !strings.Contains(sb.String(), "box") {
		t.Fatalf("String()=%q", sb.String())
	}
}

func TestDownloadRequiresPaths(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { t.Error("no request expected") })
	sb := testSandbox(c)
	if _, err := sb.DownloadFile(ctxT(t), ReadFileParams{}, "x", DownloadOptions{}); err == nil {
		t.Error("an empty source path must be rejected")
	}
	if _, err := sb.DownloadFile(ctxT(t), ReadFileParams{Path: "a"}, "", DownloadOptions{}); err == nil {
		t.Error("an empty destination must be rejected")
	}
}

func TestForkAndGetValidation(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { t.Error("no request expected") })
	if _, err := c.Fork(ctxT(t), ForkParams{}); err == nil {
		t.Error("a fork without a source must be rejected")
	}
	if _, err := c.Fork(ctxT(t), ForkParams{SourceSandbox: "x", CreateParams: CreateParams{NetworkPolicy: &NetworkPolicy{Mode: "bogus"}}}); err == nil {
		t.Error("a fork with an invalid policy must be rejected")
	}
	if _, err := c.Get(ctxT(t), GetParams{}); err == nil {
		t.Error("a get without a name must be rejected")
	}
	if _, err := c.SnapshotTree(ctxT(t), SnapshotTreeParams{}); err == nil {
		t.Error("a tree without an anchor must be rejected")
	}
}

func TestSandboxWithoutSession(t *testing.T) {
	var resumes int
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			resumes++
			writeJSON(w, 200, sandboxAndSession("box", "sess_2"))
			return
		}
		writeJSON(w, 200, map[string]any{})
	})
	sb := newSandbox(c, &wireSandboxAndSession{Sandbox: wireSandbox{Name: "box"}}, nil)
	if sb.Session() != nil || sb.Routes() != nil {
		t.Fatal("a sandbox with no session reports none")
	}
	if _, err := sb.Domain(3000); err == nil {
		t.Error("Domain without a session must fail")
	}
	if _, err := sb.Stop(ctxT(t)); err == nil {
		t.Error("Stop without a session must fail")
	}
	// An operation that needs a session starts one.
	if err := sb.MkDir(ctxT(t), "d"); err != nil {
		t.Fatal(err)
	}
	if resumes != 1 || sb.Session().ID() != "sess_2" {
		t.Fatalf("resumes=%d", resumes)
	}
}
