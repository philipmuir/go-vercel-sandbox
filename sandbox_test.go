package sandbox

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCreateSendsEveryField(t *testing.T) {
	var body map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v3/sandboxes" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		body = readBody(t, r)
		writeJSON(w, 200, sandboxAndSession("box", "sess_1"))
	})
	sb, err := c.Create(ctxT(t), CreateParams{
		Name:                       "box",
		Source:                     GitSource{URL: "https://github.com/a/b.git", Depth: 1, Revision: "main", Username: "u", Password: "p"},
		Ports:                      []int{3000},
		Timeout:                    5 * time.Minute,
		VCPUs:                      4,
		Persistent:                 PersistenceProcesses,
		Image:                      "vercel/sandbox/node:24",
		Architecture:               ArchitectureARM64,
		NetworkPolicy:              &NetworkPolicy{Allow: []string{"a.com"}},
		NetworkID:                  "net_1",
		Env:                        map[string]string{"A": "1"},
		Tags:                       map[string]string{"env": "test"},
		SnapshotExpiration:         Ptr(time.Duration(0)),
		ExpiryNotificationLeadTime: 2 * time.Minute,
		KeepLastSnapshots:          &KeepLastSnapshots{Count: 2, Expiration: Ptr(time.Hour)},
		Mounts:                     map[string]Mount{"/data": {Drive: "d1"}},
		Region:                     "sfo1",
		FailoverRegions:            []Region{"iad1"},
		Credentials:                &ManagedCredentials{NPM: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"projectId":                  "prj_1",
		"name":                       "box",
		"source":                     map[string]any{"type": "git", "url": "https://github.com/a/b.git", "depth": 1.0, "revision": "main", "username": "u", "password": "p"},
		"ports":                      []any{3000.0},
		"timeout":                    300000.0,
		"resources":                  map[string]any{"vcpus": 4.0},
		"persistent":                 "processes",
		"image":                      "vercel/sandbox/node:24",
		"architecture":               "arm64",
		"networkPolicy":              map[string]any{"allow": []any{"a.com"}},
		"networkId":                  "net_1",
		"env":                        map[string]any{"A": "1"},
		"tags":                       map[string]any{"env": "test"},
		"snapshotExpiration":         0.0,
		"expiryNotificationLeadTime": 120000.0,
		"keepLastSnapshots":          map[string]any{"count": 2.0, "expiration": 3600000.0},
		"mounts":                     map[string]any{"/data": map[string]any{"drive": "d1", "mode": "read-write"}},
		"region":                     "sfo1",
		"failoverRegions":            []any{"iad1"},
		"credentials":                map[string]any{"npm": true},
	}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("request body\n got %v\nwant %v", body, want)
	}
	if sb.Name() != "box" || sb.Session().ID() != "sess_1" {
		t.Fatalf("handle not populated: %s / %s", sb.Name(), sb.Session().ID())
	}
	if d, err := sb.Domain(3000); err != nil || d != "https://sub-3000.vercel.run" {
		t.Fatalf("Domain(3000)=%q, %v", d, err)
	}
	if _, err := sb.Domain(8080); err == nil {
		t.Fatal("Domain of an unexposed port must fail")
	}
}

func TestCreateWithNothingSetSendsOnlyDefaults(t *testing.T) {
	var body map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		body = readBody(t, r)
		writeJSON(w, 200, sandboxAndSession("box", "sess_1"))
	})
	if _, err := c.Create(ctxT(t), CreateParams{}); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"projectId": "prj_1", "ports": []any{}}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("got %v, want %v", body, want)
	}
}

func TestCreateRejectsImageWithSnapshotSource(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { t.Error("no request expected") })
	_, err := c.Create(ctxT(t), CreateParams{Source: SnapshotSource{SnapshotID: "snap_1"}, Image: "x"})
	if err == nil {
		t.Fatal("want an error")
	}
}

func TestGetPassesResume(t *testing.T) {
	var resumed bool
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/sandboxes/my box" {
			t.Errorf("path=%q", r.URL.Path)
		}
		if r.URL.Query().Get("projectId") != "prj_1" || r.URL.Query().Get("resume") != "true" {
			t.Errorf("query=%v", r.URL.Query())
		}
		out := sandboxAndSession("my box", "sess_2")
		out["resumed"] = true
		writeJSON(w, 200, out)
	})
	sb, err := c.Get(ctxT(t), GetParams{Name: "my box", Resume: Ptr(true), OnResume: func(ctx context.Context, sb *Sandbox) error {
		resumed = true
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !resumed || sb.Session().ID() != "sess_2" {
		t.Fatalf("resumed=%v session=%s", resumed, sb.Session().ID())
	}
}

func TestGetOrCreate(t *testing.T) {
	t.Run("existing sandbox is returned", func(t *testing.T) {
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				t.Errorf("unexpected %s", r.Method)
			}
			writeJSON(w, 200, sandboxAndSession("box", "sess_1"))
		})
		created := false
		_, err := c.GetOrCreate(ctxT(t), GetOrCreateParams{
			CreateParams: CreateParams{Name: "box"},
			OnCreate:     func(ctx context.Context, sb *Sandbox) error { created = true; return nil },
		})
		if err != nil || created {
			t.Fatalf("err=%v created=%v", err, created)
		}
	})

	t.Run("missing sandbox is created", func(t *testing.T) {
		var seq []string
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			seq = append(seq, r.Method+" "+r.URL.Path)
			if r.Method == http.MethodGet {
				apiErr(w, 404, "not_found", "no sandbox")
				return
			}
			writeJSON(w, 200, sandboxAndSession("box", "sess_1"))
		})
		created := false
		_, err := c.GetOrCreate(ctxT(t), GetOrCreateParams{
			CreateParams: CreateParams{Name: "box"},
			OnCreate:     func(ctx context.Context, sb *Sandbox) error { created = true; return nil },
		})
		if err != nil || !created {
			t.Fatalf("err=%v created=%v", err, created)
		}
		if want := []string{"GET /v2/sandboxes/box", "POST /v3/sandboxes"}; !reflect.DeepEqual(seq, want) {
			t.Fatalf("requests %v, want %v", seq, want)
		}
	})

	t.Run("expired snapshot is deleted and recreated", func(t *testing.T) {
		var seq []string
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			seq = append(seq, r.Method)
			switch r.Method {
			case http.MethodGet:
				apiErr(w, 410, "snapshot_not_found", "snapshot expired")
			case http.MethodDelete:
				apiErr(w, 404, "not_found", "already gone")
			default:
				writeJSON(w, 200, sandboxAndSession("box", "sess_1"))
			}
		})
		if _, err := c.GetOrCreate(ctxT(t), GetOrCreateParams{CreateParams: CreateParams{Name: "box"}}); err != nil {
			t.Fatal(err)
		}
		if want := []string{"GET", "DELETE", "POST"}; !reflect.DeepEqual(seq, want) {
			t.Fatalf("requests %v, want %v", seq, want)
		}
	})

	t.Run("other errors are returned", func(t *testing.T) {
		c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { apiErr(w, 403, "forbidden", "no") })
		_, err := c.GetOrCreate(ctxT(t), GetOrCreateParams{CreateParams: CreateParams{Name: "box"}})
		if s, _, _ := apiErrorStatus(err); s != 403 {
			t.Fatalf("got %v", err)
		}
	})
}

func TestForkSendsOverrides(t *testing.T) {
	var body map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/sandboxes/src/fork" || r.URL.Query().Get("projectId") != "prj_1" {
			t.Errorf("got %s %s %v", r.Method, r.URL.Path, r.URL.Query())
		}
		body = readBody(t, r)
		writeJSON(w, 200, sandboxAndSession("copy", "sess_3"))
	})
	sb, err := c.Fork(ctxT(t), ForkParams{SourceSandbox: "src", CreateParams: CreateParams{Name: "copy", Persistent: PersistenceOff}})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"name": "copy", "persistent": false}; !reflect.DeepEqual(body, want) {
		t.Fatalf("body %v, want %v", body, want)
	}
	if sb.Name() != "copy" {
		t.Fatalf("name=%s", sb.Name())
	}
}

func TestListFiltersAndPaginates(t *testing.T) {
	var queries []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		queries = append(queries, q.Get("cursor"))
		if q.Get("project") != "prj_1" || q.Get("tags") != "env:prod" || q.Get("limit") != "2" || q.Get("sortBy") != "name" || q.Get("namePrefix") != "b" {
			t.Errorf("query=%v", q)
		}
		switch q.Get("cursor") {
		case "":
			writeJSON(w, 200, map[string]any{"sandboxes": []any{sandboxJSON("b1", "s"), sandboxJSON("b2", "s")}, "pagination": map[string]any{"count": 2, "next": "c2"}})
		case "c2":
			writeJSON(w, 200, map[string]any{"sandboxes": []any{sandboxJSON("b3", "s")}, "pagination": map[string]any{"count": 1, "next": nil}})
		}
	})
	page, err := c.List(ctxT(t), ListParams{Limit: 2, SortBy: "name", NamePrefix: "b", Tags: map[string]string{"env": "prod"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 || page.Next != "c2" {
		t.Fatalf("first page: %d items, next=%q", len(page.Items), page.Next)
	}
	var names []string
	for info, err := range page.All(ctxT(t)) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, info.Name)
	}
	if strings.Join(names, ",") != "b1,b2,b3" {
		t.Fatalf("names=%v", names)
	}
	if !reflect.DeepEqual(queries, []string{"", "c2"}) {
		t.Fatalf("cursors requested: %v", queries)
	}
}

func TestListRejectsMultipleTags(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { t.Error("no request expected") })
	if _, err := c.List(ctxT(t), ListParams{Tags: map[string]string{"a": "1", "b": "2"}}); err == nil {
		t.Fatal("want an error")
	}
}

func TestPaginationErrorIsYielded(t *testing.T) {
	var calls atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			writeJSON(w, 200, map[string]any{"sandboxes": []any{sandboxJSON("b1", "s")}, "pagination": map[string]any{"next": "c2"}})
			return
		}
		apiErr(w, 400, "bad_cursor", "bad")
	})
	page, err := c.List(ctxT(t), ListParams{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	var iterErr error
	for info, err := range page.All(ctxT(t)) {
		if err != nil {
			iterErr = err
			break
		}
		got = append(got, info.Name)
	}
	if len(got) != 1 || iterErr == nil {
		t.Fatalf("items=%v err=%v; want one item then an error", got, iterErr)
	}
}

func TestUpdateSendsOnlyWhatIsSet(t *testing.T) {
	var bodies []map[string]any
	var paths []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		bodies = append(bodies, readBody(t, r))
		switch {
		case strings.HasSuffix(r.URL.Path, "/extend-timeout"), strings.HasSuffix(r.URL.Path, "/network-policy"):
			writeJSON(w, 200, map[string]any{"session": sessionJSON("sess_1")})
		default:
			out := sandboxJSON("box", "sess_1")
			out["tags"] = map[string]any{}
			writeJSON(w, 200, map[string]any{"sandbox": out, "routes": []any{map[string]any{"url": "u", "subdomain": "sub-8080", "port": 8080}}})
		}
	})
	sb := testSandbox(c)

	if err := sb.Update(ctxT(t), UpdateParams{Tags: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"tags": map[string]any{}}; !reflect.DeepEqual(bodies[0], want) {
		t.Fatalf("an empty tag map must be sent to clear tags and nothing else: got %v", bodies[0])
	}

	paths, bodies = nil, nil
	err := sb.Update(ctxT(t), UpdateParams{
		Timeout:                8 * time.Minute, // session has 5m: extend by 3m
		VCPUs:                  2,
		NetworkPolicy:          DenyAll(),
		NetworkID:              Ptr(""),
		Ports:                  []int{8080},
		ClearKeepLastSnapshots: true,
		FailoverRegions:        []Region{},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantPaths := []string{
		"POST /v2/sandboxes/sessions/sess_1/extend-timeout",
		"POST /v2/sandboxes/sessions/sess_1/network-policy",
		"PATCH /v2/sandboxes/box",
	}
	if !reflect.DeepEqual(paths, wantPaths) {
		t.Fatalf("requests %v\nwant %v", paths, wantPaths)
	}
	if want := map[string]any{"duration": 180000.0}; !reflect.DeepEqual(bodies[0], want) {
		t.Fatalf("extend body %v, want %v", bodies[0], want)
	}
	wantPatch := map[string]any{
		"timeout":           480000.0,
		"resources":         map[string]any{"vcpus": 2.0, "memory": 4096.0},
		"networkPolicy":     map[string]any{"mode": "deny-all"},
		"networkId":         nil,
		"ports":             []any{8080.0},
		"keepLastSnapshots": nil,
		"failoverRegions":   []any{},
	}
	if !reflect.DeepEqual(bodies[2], wantPatch) {
		t.Fatalf("patch body\n got %v\nwant %v", bodies[2], wantPatch)
	}
	if d, err := sb.Domain(8080); err != nil || d != "https://sub-8080.vercel.run" {
		t.Fatalf("routes were not refreshed after a ports update: %q, %v", d, err)
	}
}

func TestStopReturnsSessionAndSnapshot(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/sandboxes/sessions/sess_1/stop" {
			t.Errorf("path=%s", r.URL.Path)
		}
		sess := sessionJSON("sess_1")
		sess["status"] = "stopped"
		sess["stopReason"] = "requested"
		box := sandboxJSON("box", "sess_1")
		box["status"] = "stopped"
		writeJSON(w, 200, map[string]any{"session": sess, "sandbox": box, "snapshot": map[string]any{"id": "snap_9", "status": "created", "sizeBytes": 42}})
	})
	sb := testSandbox(c)
	res, err := sb.Stop(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if res.Session.Status != StatusStopped || res.Session.StopReason != StopReasonRequested {
		t.Fatalf("session=%+v", res.Session)
	}
	if res.Snapshot == nil || res.Snapshot.ID != "snap_9" || res.Snapshot.SizeBytes != 42 {
		t.Fatalf("snapshot=%+v", res.Snapshot)
	}
	if sb.Info().Status != StatusStopped || sb.Session().Info().Status != StatusStopped {
		t.Fatal("handles were not updated with the stopped state")
	}
}

func TestDeleteAndSessionListing(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete:
			if r.URL.Query().Get("deleteOrphanSnapshots") != "true" {
				t.Errorf("query=%v", r.URL.Query())
			}
			writeJSON(w, 200, map[string]any{"sandbox": sandboxJSON("box", "sess_1")})
		case r.URL.Path == "/v2/sandboxes/sessions":
			if r.URL.Query().Get("name") != "box" || r.URL.Query().Get("sortOrder") != "desc" {
				t.Errorf("query=%v", r.URL.Query())
			}
			writeJSON(w, 200, map[string]any{"sessions": []any{sessionJSON("sess_1")}, "pagination": map[string]any{"next": nil}})
		}
	})
	sb := testSandbox(c)
	page, err := sb.ListSessions(ctxT(t), ListSessionsParams{SortOrder: SortDescending})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != "sess_1" {
		t.Fatalf("page=%+v err=%v", page, err)
	}
	if err := sb.Delete(ctxT(t), DeleteParams{DeleteOrphanSnapshots: true}); err != nil {
		t.Fatal(err)
	}
}

func TestMissingSandboxIsErrNotExist(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) { apiErr(w, 404, "not_found", "nope") })
	_, err := c.Get(ctxT(t), GetParams{Name: "ghost"})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v", err)
	}
}
