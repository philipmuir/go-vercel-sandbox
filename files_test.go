package sandbox

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestNormalizePath(t *testing.T) {
	tests := []struct {
		file, cwd, extract, want string
	}{
		{"foo.txt", "/vercel/sandbox", "/", "vercel/sandbox/foo.txt"},
		{"a/b/c.txt", "/vercel/sandbox", "/", "vercel/sandbox/a/b/c.txt"},
		{"/etc/hosts", "/vercel/sandbox", "/", "etc/hosts"},
		{"../up.txt", "/vercel/sandbox", "/", "vercel/up.txt"},
		{"../../../../etc/passwd", "/vercel/sandbox", "/", "etc/passwd"},
		{"/a//b/../c.txt", "/vercel/sandbox", "/", "a/c.txt"},
		{"./x/./y.txt", "/vercel/sandbox", "/", "vercel/sandbox/x/y.txt"},
		{"foo.txt", "/vercel/sandbox", "/vercel/sandbox", "foo.txt"},
		{"/vercel/other/f", "/vercel/sandbox", "/vercel/sandbox", "../other/f"},
		{"/tmp/f", "/vercel/sandbox", "/vercel/sandbox", "../../tmp/f"},
	}
	for _, tt := range tests {
		got, err := normalizePath(tt.file, tt.cwd, tt.extract)
		if err != nil || got != tt.want {
			t.Errorf("normalizePath(%q, %q, %q) = %q, %v; want %q", tt.file, tt.cwd, tt.extract, got, err, tt.want)
		}
	}
	if _, err := normalizePath("f", "relative", "/"); err == nil {
		t.Error("a relative cwd must be rejected")
	}
	if _, err := normalizePath("f", "/abs", "relative"); err == nil {
		t.Error("a relative extract directory must be rejected")
	}
}

type tarEntry struct {
	Name    string
	Content string
	Mode    int64
}

func readTarGz(t *testing.T, r io.Reader) []tarEntry {
	t.Helper()
	gz, err := gzip.NewReader(r)
	if err != nil {
		t.Fatalf("upload is not gzip: %v", err)
	}
	tr := tar.NewReader(gz)
	var entries []tarEntry
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return entries
		}
		if err != nil {
			t.Fatalf("upload is not a valid tar: %v", err)
		}
		content, _ := io.ReadAll(tr)
		entries = append(entries, tarEntry{hdr.Name, string(content), hdr.Mode})
	}
}

// Review focus 4 is covered here too: paths are normalised before upload.
func TestWriteFilesUploadsGzippedTar(t *testing.T) {
	var got []tarEntry
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/sandboxes/sessions/sess_1/fs/write" {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Content-Type") != "application/gzip" || r.Header.Get("X-Cwd") != "/" {
			t.Errorf("headers: content-type=%q x-cwd=%q", r.Header.Get("Content-Type"), r.Header.Get("X-Cwd"))
		}
		got = readTarGz(t, r.Body)
		writeJSON(w, 200, map[string]any{})
	})
	err := testSandbox(c).WriteFiles(ctxT(t), []File{
		{Path: "hello.txt", Content: []byte("hello")},
		{Path: "/usr/local/bin/run", Content: []byte("#!/bin/sh\n"), Mode: 0o755},
		{Path: "../escape.txt", Content: []byte("x")},
		{Path: "stream.bin", Reader: strings.NewReader("streamed"), Size: 8},
		{Path: "buffered.bin", Reader: strings.NewReader("buffered")},
		{Path: "empty", Content: nil},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []tarEntry{
		{"vercel/sandbox/hello.txt", "hello", 0o644},
		{"usr/local/bin/run", "#!/bin/sh\n", 0o755},
		{"vercel/escape.txt", "x", 0o644},
		{"vercel/sandbox/stream.bin", "streamed", 0o644},
		{"vercel/sandbox/buffered.bin", "buffered", 0o644},
		{"vercel/sandbox/empty", "", 0o644},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tar entries\n got %+v\nwant %+v", got, want)
	}
}

func TestWriteFilesReportsShortReader(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		writeJSON(w, 200, map[string]any{})
	})
	err := testSandbox(c).WriteFiles(ctxT(t), []File{{Path: "f", Reader: strings.NewReader("abc"), Size: 10}})
	if err == nil || !strings.Contains(err.Error(), "shorter than its declared size") {
		t.Fatalf("got %v", err)
	}
}

func TestWriteFilesServerError(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		apiErr(w, 400, "bad_archive", "cannot extract")
	})
	err := testSandbox(c).WriteFiles(ctxT(t), []File{{Path: "f", Content: []byte("x")}})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != "bad_archive" {
		t.Fatalf("got %v", err)
	}
}

func fileServer(t *testing.T, files map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/sandboxes/sessions/sess_1/fs/read" {
			t.Errorf("unexpected %s", r.URL.Path)
		}
		body := readBody(t, r)
		content, ok := files[body["path"].(string)]
		if !ok {
			apiErr(w, 404, "not_found", "file not found")
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write([]byte(content))
	}
}

func TestReadFile(t *testing.T) {
	c := newTestClient(t, fileServer(t, map[string]string{"a.txt": "alpha"}))
	sb := testSandbox(c)

	data, err := sb.ReadFileBytes(ctxT(t), ReadFileParams{Path: "a.txt"})
	if err != nil || string(data) != "alpha" {
		t.Fatalf("got %q, %v", data, err)
	}
	rc, err := sb.ReadFile(ctxT(t), ReadFileParams{Path: "a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	streamed, _ := io.ReadAll(rc)
	rc.Close()
	if string(streamed) != "alpha" {
		t.Fatalf("streamed %q", streamed)
	}

	_, err = sb.ReadFileBytes(ctxT(t), ReadFileParams{Path: "missing.txt"})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v, want fs.ErrNotExist", err)
	}
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != 404 {
		t.Fatalf("the APIError should still be reachable, got %v", err)
	}
}

func TestReadFileRejectsErrorPayloads(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"error": map[string]any{"message": "surprise"}})
	})
	_, err := testSandbox(c).ReadFileBytes(ctxT(t), ReadFileParams{Path: "a.txt"})
	var ae *APIError
	if !errors.As(err, &ae) || !strings.Contains(ae.Message, "Unexpected response reading file") {
		t.Fatalf("a JSON body must not be returned as file content, got %v", err)
	}
}

func TestDownloadFile(t *testing.T) {
	c := newTestClient(t, fileServer(t, map[string]string{"report.csv": "a,b\n1,2\n"}))
	sb := testSandbox(c)
	dir := t.TempDir()

	dst := filepath.Join(dir, "nested", "out", "report.csv")
	if _, err := sb.DownloadFile(ctxT(t), ReadFileParams{Path: "report.csv"}, dst, DownloadOptions{}); err == nil {
		t.Fatal("without MkdirAll a missing parent directory must fail")
	}
	got, err := sb.DownloadFile(ctxT(t), ReadFileParams{Path: "report.csv"}, dst, DownloadOptions{MkdirAll: true})
	if err != nil {
		t.Fatal(err)
	}
	if got != dst {
		t.Fatalf("returned %q, want %q", got, dst)
	}
	if data, _ := os.ReadFile(dst); string(data) != "a,b\n1,2\n" {
		t.Fatalf("file content %q", data)
	}

	missing := filepath.Join(dir, "missing.csv")
	_, err = sb.DownloadFile(ctxT(t), ReadFileParams{Path: "nope.csv"}, missing, DownloadOptions{})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v", err)
	}
	if _, statErr := os.Stat(missing); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatal("no local file should be created for a missing source")
	}
}

func TestMkDir(t *testing.T) {
	var body map[string]any
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/sandboxes/sessions/sess_1/fs/mkdir" {
			t.Errorf("path=%s", r.URL.Path)
		}
		body = readBody(t, r)
		writeJSON(w, 200, map[string]any{})
	})
	if err := testSandbox(c).MkDir(ctxT(t), "data"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(body, map[string]any{"path": "data"}) {
		t.Fatalf("body=%v", body)
	}
}
