package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// newTestClient returns a client wired to a test server running h, with
// retry delays shrunk so tests do not wait.
func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := NewClient(ClientOptions{
		Credentials: &Credentials{Token: "tok", TeamID: "team_1", ProjectID: "prj_1"},
		BaseURL:     srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	c.t.retryBase = time.Millisecond
	return c
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func apiErr(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": message}})
}

func readBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("request body is not JSON: %v: %s", err, raw)
	}
	return m
}

func sessionJSON(id string) map[string]any {
	return map[string]any{
		"id": id, "memory": 4096, "vcpus": 2, "region": "iad1", "timeout": 300000,
		"status": "running", "requestedAt": 1700000000000, "createdAt": 1700000000000,
		"updatedAt": 1700000001000, "cwd": "/vercel/sandbox",
	}
}

func sandboxJSON(name, sessionID string) map[string]any {
	return map[string]any{
		"name": name, "persistent": true, "status": "running", "currentSessionId": sessionID,
		"createdAt": 1700000000000, "updatedAt": 1700000001000, "timeout": 300000,
	}
}

func sandboxAndSession(name, sessionID string) map[string]any {
	return map[string]any{
		"sandbox": sandboxJSON(name, sessionID),
		"session": sessionJSON(sessionID),
		"routes":  []map[string]any{{"url": "https://sub-3000.vercel.run", "subdomain": "sub-3000", "port": 3000}},
	}
}

func commandJSON(id string, exit *int) map[string]any {
	m := map[string]any{"id": id, "name": "echo", "args": []string{"hi"}, "cwd": "/vercel/sandbox", "sessionId": "sess_1", "exitCode": nil, "startedAt": 1700000002000}
	if exit != nil {
		m["exitCode"] = *exit
		m["durationMs"] = 12
	}
	return m
}

// ndjson writes records as a newline-delimited JSON stream and flushes.
func ndjson(w http.ResponseWriter, records ...any) {
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/x-ndjson")
	}
	for _, r := range records {
		b, _ := json.Marshal(r)
		w.Write(append(b, '\n'))
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func logRec(stream, data string) map[string]any {
	return map[string]any{"stream": stream, "data": data}
}

// testSandbox returns a Sandbox handle named "box" on session "sess_1"
// without any request.
func testSandbox(c *Client) *Sandbox {
	var out wireSandboxAndSession
	b, _ := json.Marshal(sandboxAndSession("box", "sess_1"))
	json.Unmarshal(b, &out)
	return newSandbox(c, &out, nil)
}

// ranCommand records one command the fake shell was asked to run.
type ranCommand struct {
	Cmd  string
	Args []string
	Sudo bool
	Cwd  string
}

func (r ranCommand) String() string {
	s := r.Cmd + " " + strings.Join(r.Args, " ")
	if r.Sudo {
		s = "sudo: " + s
	}
	return strings.TrimSpace(s)
}

// fakeShell serves the command endpoint, answering each command through
// respond, and records what was run.
type fakeShell struct {
	mu      sync.Mutex
	ran     []ranCommand
	respond func(c ranCommand) (exit int, stdout, stderr string)
	// other handles every non-command request.
	other http.HandlerFunc
}

func (f *fakeShell) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.ran))
	for i, c := range f.ran {
		out[i] = c.String()
	}
	return out
}

func (f *fakeShell) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/cmd") {
			if f.other != nil {
				f.other(w, r)
				return
			}
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		body := readBody(t, r)
		rc := ranCommand{Cmd: body["command"].(string)}
		for _, a := range body["args"].([]any) {
			rc.Args = append(rc.Args, a.(string))
		}
		rc.Sudo, _ = body["sudo"].(bool)
		rc.Cwd, _ = body["cwd"].(string)
		f.mu.Lock()
		f.ran = append(f.ran, rc)
		id := fmt.Sprintf("cmd_%d", len(f.ran))
		f.mu.Unlock()

		exit, stdout, stderr := 0, "", ""
		if f.respond != nil {
			exit, stdout, stderr = f.respond(rc)
		}
		records := []any{map[string]any{"command": commandJSON(id, nil)}}
		if stdout != "" {
			records = append(records, logRec("stdout", stdout))
		}
		if stderr != "" {
			records = append(records, logRec("stderr", stderr))
		}
		records = append(records, map[string]any{"command": commandJSON(id, &exit)})
		ndjson(w, records...)
	}
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}
