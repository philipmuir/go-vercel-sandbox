package sandbox

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func snapshotJSON(id string) map[string]any {
	return map[string]any{
		"id": id, "sourceSessionId": "sess_1", "region": "iad1", "regions": []string{"iad1", "sfo1"},
		"status": "created", "sizeBytes": 2048, "createdAt": 1700000000000, "updatedAt": 1700000001000,
		"expiresAt": 1700003600000, "parentId": "snap_0",
	}
}

func TestSessionSnapshot(t *testing.T) {
	var bodies []map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/sandboxes/sessions/sess_1/snapshot" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		bodies = append(bodies, readBody(t, r))
		sess := sessionJSON("sess_1")
		sess["status"] = "stopped"
		writeJSON(w, 200, map[string]any{"snapshot": snapshotJSON("snap_1"), "session": sess})
	})
	sb := testSandbox(c)

	snap, err := sb.Snapshot(ctxT(t), SnapshotParams{})
	if err != nil {
		t.Fatal(err)
	}
	if bodies[0] != nil {
		t.Fatalf("no body expected without an expiration, got %v", bodies[0])
	}
	info := snap.Info()
	if snap.ID() != "snap_1" || info.SizeBytes != 2048 || info.ParentID != "snap_0" || info.Status != SnapshotCreated {
		t.Fatalf("info=%+v", info)
	}
	if !reflect.DeepEqual(info.Regions, []Region{"iad1", "sfo1"}) || !info.ExpiresAt.Equal(time.UnixMilli(1700003600000)) {
		t.Fatalf("info=%+v", info)
	}
	if !info.LastUsedAt.IsZero() {
		t.Fatalf("an absent timestamp must be zero: %v", info.LastUsedAt)
	}
	if sb.Session().Info().Status != StatusStopped {
		t.Fatal("the session should reflect that snapshotting stopped it")
	}

	if _, err := sb.Snapshot(ctxT(t), SnapshotParams{Expiration: Ptr(time.Duration(0))}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(bodies[1], map[string]any{"expiration": 0.0}) {
		t.Fatalf("an explicit zero expiration must be sent: %v", bodies[1])
	}
}

func TestGetAndDeleteSnapshot(t *testing.T) {
	var seq []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		seq = append(seq, r.Method+" "+r.URL.Path)
		s := snapshotJSON("snap_1")
		if r.Method == http.MethodDelete {
			s["status"] = "deleted"
		}
		writeJSON(w, 200, map[string]any{"snapshot": s})
	})
	snap, err := c.GetSnapshot(ctxT(t), "snap_1")
	if err != nil {
		t.Fatal(err)
	}
	if err := snap.Delete(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	if snap.Info().Status != SnapshotDeleted {
		t.Fatalf("status=%s", snap.Info().Status)
	}
	want := []string{"GET /v2/sandboxes/snapshots/snap_1", "DELETE /v2/sandboxes/snapshots/snap_1"}
	if !reflect.DeepEqual(seq, want) {
		t.Fatalf("requests %v, want %v", seq, want)
	}
	if _, err := c.GetSnapshot(ctxT(t), ""); err == nil {
		t.Fatal("an empty ID must be rejected")
	}
}

func TestListSnapshots(t *testing.T) {
	var names []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v2/sandboxes/snapshots" || q.Get("project") != "prj_1" {
			t.Errorf("got %s %v", r.URL.Path, q)
		}
		names = append(names, q.Get("name"))
		if q.Get("cursor") == "" {
			writeJSON(w, 200, map[string]any{"snapshots": []any{snapshotJSON("snap_1")}, "pagination": map[string]any{"next": "c2"}})
			return
		}
		writeJSON(w, 200, map[string]any{"snapshots": []any{snapshotJSON("snap_2")}, "pagination": map[string]any{"next": nil}})
	})
	page, err := c.ListSnapshots(ctxT(t), ListSnapshotsParams{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for s, err := range page.All(ctxT(t)) {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, s.ID)
	}
	if strings.Join(ids, ",") != "snap_1,snap_2" {
		t.Fatalf("ids=%v", ids)
	}

	// Through a sandbox, the listing is scoped to that sandbox.
	names = nil
	if _, err := testSandbox(c).ListSnapshots(ctxT(t), ListSnapshotsParams{}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(names, []string{"box"}) {
		t.Fatalf("name filter=%v, want box", names)
	}
}

func TestSnapshotTree(t *testing.T) {
	var anchors []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v2/sandboxes/snapshots/tree" || q.Get("sortOrder") != "desc" || q.Get("limit") != "5" {
			t.Errorf("got %s %v", r.URL.Path, q)
		}
		anchors = append(anchors, q.Get("snapshotId"))
		node := func(id string) map[string]any {
			return map[string]any{"snapshot": snapshotJSON(id), "siblings": []any{snapshotJSON(id + "_sib")}, "count": "1"}
		}
		if q.Get("snapshotId") == "snap_3" {
			writeJSON(w, 200, map[string]any{"snapshots": []any{node("snap_3"), node("snap_2")}, "pagination": map[string]any{"next": "snap_1"}})
			return
		}
		writeJSON(w, 200, map[string]any{"snapshots": []any{node("snap_1")}, "pagination": map[string]any{"next": nil}})
	})
	page, err := c.SnapshotTree(ctxT(t), SnapshotTreeParams{SnapshotID: "snap_3", Limit: 5, SortOrder: SortDescending})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for n, err := range page.All(ctxT(t)) {
		if err != nil {
			t.Fatal(err)
		}
		if len(n.Siblings) != 1 || n.Siblings[0].ID != n.Snapshot.ID+"_sib" || n.Count != "1" {
			t.Fatalf("node=%+v", n)
		}
		ids = append(ids, n.Snapshot.ID)
	}
	if strings.Join(ids, ",") != "snap_3,snap_2,snap_1" {
		t.Fatalf("ids=%v", ids)
	}
	if !reflect.DeepEqual(anchors, []string{"snap_3", "snap_1"}) {
		t.Fatalf("the next page must be anchored at the returned cursor: %v", anchors)
	}
}

func TestSessionOperations(t *testing.T) {
	var seq []string
	var bodies []map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		seq = append(seq, strings.TrimPrefix(r.URL.Path, "/v2/sandboxes/sessions/sess_1"))
		bodies = append(bodies, readBody(t, r))
		switch {
		case strings.HasSuffix(r.URL.Path, "/interactive"):
			writeJSON(w, 200, map[string]any{"url": "wss://pty.example", "token": "tkn"})
		default:
			sess := sessionJSON("sess_1")
			sess["timeout"] = 600000
			sess["networkPolicy"] = map[string]any{"mode": "custom", "allowedDomains": []string{"a.com"}}
			writeJSON(w, 200, map[string]any{"session": sess})
		}
	})
	sb := testSandbox(c)

	if err := sb.ExtendTimeout(ctxT(t), 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	if sb.Session().Info().Timeout != 10*time.Minute {
		t.Fatalf("timeout=%v", sb.Session().Info().Timeout)
	}
	got, err := sb.UpdateNetworkPolicy(ctxT(t), &NetworkPolicy{Allow: []string{"a.com"}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, &NetworkPolicy{Allow: []string{"a.com"}}) {
		t.Fatalf("policy in effect=%+v", got)
	}
	pty, err := sb.OpenInteractive(ctxT(t))
	if err != nil || pty.URL != "wss://pty.example" || pty.Token != "tkn" {
		t.Fatalf("pty=%+v err=%v", pty, err)
	}

	if want := []string{"/extend-timeout", "/network-policy", "/interactive"}; !reflect.DeepEqual(seq, want) {
		t.Fatalf("requests %v, want %v", seq, want)
	}
	if !reflect.DeepEqual(bodies[0], map[string]any{"duration": 300000.0}) {
		t.Fatalf("extend body=%v", bodies[0])
	}
	if !reflect.DeepEqual(bodies[1], map[string]any{"allow": []any{"a.com"}}) {
		t.Fatalf("policy body=%v", bodies[1])
	}

	if _, err := sb.UpdateNetworkPolicy(ctxT(t), &NetworkPolicy{Mode: "bogus"}); err == nil {
		t.Fatal("an invalid policy must be rejected before any request")
	}
	if len(seq) != 3 {
		t.Fatalf("an invalid policy reached the API: %v", seq)
	}
}
