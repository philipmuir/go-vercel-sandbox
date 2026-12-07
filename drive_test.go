package sandbox

import (
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"
	"time"
)

func driveJSON(name string) map[string]any {
	return map[string]any{
		"id": "drv_" + name, "name": name, "projectId": "prj_1", "region": "syd1", "maxSizeBytes": 8192,
		"currentSessionId": "sess_1", "currentSandboxName": "box", "createdAt": 1700000000000, "updatedAt": 1700000001000,
	}
}

func driveSnapshotJSON(drive, name string) map[string]any {
	return map[string]any{
		"id": "dsnap_" + name, "name": name, "driveId": "drv_" + drive, "driveName": drive, "projectId": "prj_1",
		"region": "syd1", "maxSizeBytes": 8192, "sizeBytes": 512, "createdAt": 1700000002000,
	}
}

func TestGetOrCreateDrive(t *testing.T) {
	var body map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/drives/work" || r.URL.Query().Get("teamId") != "team_1" {
			t.Errorf("got %s %s", r.Method, r.URL)
		}
		body = readBody(t, r)
		writeJSON(w, 200, map[string]any{"drive": driveJSON("work")})
	})
	d, err := c.GetOrCreateDrive(ctxT(t), GetOrCreateDriveParams{Name: "work", Region: "syd1", MaxSizeBytes: 8192})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"projectId": "prj_1", "region": "syd1", "maxSizeBytes": float64(8192)}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("body=%v want %v", body, want)
	}
	info := d.Info()
	if d.Name() != "work" || info.ID != "drv_work" || info.Region != "syd1" || info.MaxSizeBytes != 8192 ||
		info.CurrentSandboxName != "box" || !info.CreatedAt.Equal(time.UnixMilli(1700000000000)) {
		t.Fatalf("info=%+v", info)
	}
}

func TestGetOrCreateDriveLeavesDefaultsOut(t *testing.T) {
	var body map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		body = readBody(t, r)
		drive := driveJSON("work")
		delete(drive, "region")
		writeJSON(w, 200, map[string]any{"drive": drive})
	})
	d, err := c.GetOrCreateDrive(ctxT(t), GetOrCreateDriveParams{Name: "work"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(body, map[string]any{"projectId": "prj_1"}) {
		t.Fatalf("body=%v", body)
	}
	if d.Info().Region != DefaultRegion {
		t.Fatalf("a drive with no region reported should read as the default, got %q", d.Info().Region)
	}
}

func TestDriveValidation(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("no request expected, got %s %s", r.Method, r.URL.Path)
	})
	for _, name := range []string{"", "has space", "a/b", string(make([]byte, 65))} {
		if _, err := c.GetDrive(ctxT(t), name); err == nil {
			t.Errorf("GetDrive(%q) should be refused", name)
		}
		if _, err := c.GetOrCreateDrive(ctxT(t), GetOrCreateDriveParams{Name: name}); err == nil {
			t.Errorf("GetOrCreateDrive(%q) should be refused", name)
		}
	}
	for _, size := range []int64{-4096, 1000, 4097} {
		if _, err := c.GetOrCreateDrive(ctxT(t), GetOrCreateDriveParams{Name: "work", MaxSizeBytes: size}); err == nil {
			t.Errorf("MaxSizeBytes %d should be refused", size)
		}
	}
	d := &Drive{c: c, info: DriveInfo{Name: "work"}}
	if _, err := d.Fork(ctxT(t), "bad name"); err == nil {
		t.Error("Fork to an invalid name should be refused")
	}
	if _, err := d.Snapshot(ctxT(t), "bad name"); err == nil {
		t.Error("Snapshot with an invalid name should be refused")
	}
	if err := d.Delete(ctxT(t)); err == nil {
		t.Error("Delete of a drive with no ID should be refused")
	}
}

func TestGetDriveNotFound(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/drives/gone" || r.URL.Query().Get("projectId") != "prj_1" {
			t.Errorf("got %s %s", r.Method, r.URL)
		}
		apiErr(w, 404, "not_found", "Drive not found")
	})
	_, err := c.GetDrive(ctxT(t), "gone")
	var apiError *APIError
	if !errors.As(err, &apiError) || apiError.Code != "not_found" {
		t.Fatalf("err=%v", err)
	}
}

func TestListDrivesPages(t *testing.T) {
	var queries []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/drives" {
			t.Errorf("got %s", r.URL.Path)
		}
		q := r.URL.Query()
		queries = append(queries, q.Get("namePrefix")+"|"+q.Get("limit")+"|"+q.Get("sortOrder")+"|"+q.Get("sortBy")+"|"+q.Get("cursor")+"|"+q.Get("projectId"))
		if q.Get("cursor") == "" {
			writeJSON(w, 200, map[string]any{"drives": []any{driveJSON("a")}, "pagination": map[string]any{"count": 1, "next": "c2"}})
			return
		}
		writeJSON(w, 200, map[string]any{"drives": []any{driveJSON("b")}, "pagination": map[string]any{"count": 1, "next": nil}})
	})
	page, err := c.ListDrives(ctxT(t), ListDrivesParams{NamePrefix: "w", Limit: 1, SortOrder: SortDescending, SortBy: "name"})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for d, err := range page.All(ctxT(t)) {
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, d.Name)
	}
	if !reflect.DeepEqual(names, []string{"a", "b"}) {
		t.Fatalf("names=%v", names)
	}
	want := []string{"w|1|desc|name||prj_1", "w|1|desc|name|c2|prj_1"}
	if !reflect.DeepEqual(queries, want) {
		t.Fatalf("queries=%v want %v", queries, want)
	}
}

func TestDriveForkAndDelete(t *testing.T) {
	var seen []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.URL.Query().Get("projectId"))
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/drives/work/fork":
			if body := readBody(t, r); body["name"] != "copy" {
				t.Errorf("fork body=%v", body)
			}
			writeJSON(w, 200, map[string]any{"drive": driveJSON("copy")})
		case r.Method == http.MethodDelete:
			writeJSON(w, 200, map[string]any{"drive": driveJSON("copy")})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	d := &Drive{c: c, info: DriveInfo{ID: "drv_work", Name: "work"}}
	fork, err := d.Fork(ctxT(t), "copy")
	if err != nil {
		t.Fatal(err)
	}
	if fork.Name() != "copy" {
		t.Fatalf("fork=%+v", fork.Info())
	}
	if err := fork.Delete(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	// A drive is forked by name and deleted by ID.
	want := []string{"POST /v1/drives/work/fork prj_1", "DELETE /v1/drives/drv_copy prj_1"}
	if !reflect.DeepEqual(seen, want) {
		t.Fatalf("seen=%v want %v", seen, want)
	}
}

func TestDriveSnapshots(t *testing.T) {
	var seen []string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/drives/work/snapshots":
			if body := readBody(t, r); body["name"] != "v1" || body["projectId"] != "prj_1" {
				t.Errorf("snapshot body=%v", body)
			}
			writeJSON(w, 200, map[string]any{"snapshot": driveSnapshotJSON("work", "v1")})
		case "GET /v1/drives/work/snapshots/v1":
			writeJSON(w, 200, map[string]any{"snapshot": driveSnapshotJSON("work", "v1")})
		case "GET /v1/drives/work/snapshots":
			writeJSON(w, 200, map[string]any{"snapshots": []any{driveSnapshotJSON("work", "v1")}, "pagination": map[string]any{"count": 1, "next": nil}})
		case "POST /v1/drives/work/snapshots/v1/fork":
			writeJSON(w, 200, map[string]any{"drive": driveJSON("from-v1")})
		case "DELETE /v1/drives/drv_work/snapshots/dsnap_v1":
			writeJSON(w, 200, map[string]any{"snapshot": driveSnapshotJSON("work", "v1")})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	d := &Drive{c: c, info: DriveInfo{ID: "drv_work", Name: "work"}}
	snap, err := d.Snapshot(ctxT(t), "v1")
	if err != nil {
		t.Fatal(err)
	}
	info := snap.Info()
	if snap.Name() != "v1" || info.DriveName != "work" || info.SizeBytes != 512 || !info.CreatedAt.Equal(time.UnixMilli(1700000002000)) {
		t.Fatalf("info=%+v", info)
	}
	if _, err := d.GetSnapshot(ctxT(t), "v1"); err != nil {
		t.Fatal(err)
	}
	page, err := d.ListSnapshots(ctxT(t), ListDriveSnapshotsParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].Name != "v1" || page.Next != "" {
		t.Fatalf("page=%+v", page)
	}
	fork, err := snap.Fork(ctxT(t), "from-v1")
	if err != nil {
		t.Fatal(err)
	}
	if fork.Name() != "from-v1" {
		t.Fatalf("fork=%+v", fork.Info())
	}
	if err := snap.Delete(ctxT(t)); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"POST /v1/drives/work/snapshots", "GET /v1/drives/work/snapshots/v1", "GET /v1/drives/work/snapshots",
		"POST /v1/drives/work/snapshots/v1/fork", "DELETE /v1/drives/drv_work/snapshots/dsnap_v1",
	}
	if !reflect.DeepEqual(seen, want) {
		t.Fatalf("seen=%v want %v", seen, want)
	}
}

func TestDriveMountValues(t *testing.T) {
	d := &Drive{info: DriveInfo{Name: "work"}}
	s := &DriveSnapshot{info: DriveSnapshotInfo{DriveName: "work", Name: "v1"}}
	cases := []struct {
		mount Mount
		want  string
	}{
		{d.Mount(), `{"drive":"work","mode":"read-write"}`},
		{d.SnapshotMount(), `{"drive":"work","mode":"snapshot"}`},
		{s.Mount(), `{"drive":"work","snapshot":"v1","mode":"snapshot"}`},
	}
	for _, tc := range cases {
		got, err := json.Marshal(tc.mount)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tc.want {
			t.Errorf("got %s want %s", got, tc.want)
		}
	}
}
