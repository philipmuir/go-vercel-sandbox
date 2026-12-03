package sandbox

import (
	"errors"
	"io"
	"io/fs"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fsFixture runs FileSystem operations against a fake shell.
func fsFixture(t *testing.T, respond func(c ranCommand) (int, string, string)) (*FileSystem, *fakeShell) {
	t.Helper()
	shell := &fakeShell{respond: respond}
	c := newTestClient(t, shell.handler(t))
	return testSandbox(c).FS(), shell
}

func TestFileSystemCommands(t *testing.T) {
	tests := []struct {
		name string
		call func(f *FileSystem) error
		want string
	}{
		{"MkdirAll", func(f *FileSystem) error { return f.MkdirAll(ctxT(t), "a/b") }, "mkdir -p a/b"},
		{"Remove", func(f *FileSystem) error { return f.Remove(ctxT(t), "f") }, "rm f"},
		{"RemoveAll", func(f *FileSystem) error { return f.RemoveAll(ctxT(t), "d") }, "rm -rf d"},
		{"Rmdir", func(f *FileSystem) error { return f.Rmdir(ctxT(t), "d") }, "rmdir d"},
		{"Rename", func(f *FileSystem) error { return f.Rename(ctxT(t), "a", "b") }, "mv a b"},
		{"CopyFile", func(f *FileSystem) error { return f.CopyFile(ctxT(t), "a", "b") }, "cp a b"},
		{"Chmod", func(f *FileSystem) error { return f.Chmod(ctxT(t), "f", 0o750) }, "chmod 750 f"},
		{"Chmod setgid", func(f *FileSystem) error { return f.Chmod(ctxT(t), "d", 0o770|fs.ModeSetgid) }, "chmod 2770 d"},
		{"Chown", func(f *FileSystem) error { return f.Chown(ctxT(t), "f", 1000, 1001) }, "chown 1000:1001 f"},
		{"Symlink", func(f *FileSystem) error { return f.Symlink(ctxT(t), "target", "link") }, "ln -s target link"},
		{"Truncate", func(f *FileSystem) error { return f.Truncate(ctxT(t), "f", 10) }, "truncate -s 10 f"},
		{"Access", func(f *FileSystem) error { return f.Access(ctxT(t), "f") }, "test -e f"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, shell := fsFixture(t, nil)
			if err := tt.call(f); err != nil {
				t.Fatal(err)
			}
			if got := shell.commands(); !reflect.DeepEqual(got, []string{tt.want}) {
				t.Fatalf("ran %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFileSystemErrorMapping(t *testing.T) {
	tests := []struct {
		name   string
		stderr string
		is     error
	}{
		{"missing", "rm: cannot remove 'f': No such file or directory\n", fs.ErrNotExist},
		{"exists", "ln: failed to create symbolic link 'f': File exists\n", fs.ErrExist},
		{"permission", "rm: cannot remove 'f': Permission denied\n", fs.ErrPermission},
		{"not permitted", "chown: changing ownership of 'f': Operation not permitted\n", fs.ErrPermission},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, _ := fsFixture(t, func(ranCommand) (int, string, string) { return 1, "", tt.stderr })
			err := f.Remove(ctxT(t), "f")
			if !errors.Is(err, tt.is) {
				t.Fatalf("got %v, want %v", err, tt.is)
			}
			var pe *fs.PathError
			if !errors.As(err, &pe) || pe.Op != "remove" || pe.Path != "f" {
				t.Fatalf("got %#v, want a PathError for remove f", err)
			}
		})
	}

	t.Run("other failures keep the command's message", func(t *testing.T) {
		f, _ := fsFixture(t, func(ranCommand) (int, string, string) {
			return 1, "", "rmdir: failed to remove 'd': Directory not empty\n"
		})
		err := f.Rmdir(ctxT(t), "d")
		if err == nil || !strings.Contains(err.Error(), "Directory not empty") {
			t.Fatalf("got %v", err)
		}
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
			t.Fatalf("an unrelated failure must not be reported as missing or forbidden: %v", err)
		}
	})

	t.Run("silent failure names the command and status", func(t *testing.T) {
		f, _ := fsFixture(t, func(ranCommand) (int, string, string) { return 7, "", "" })
		err := f.Truncate(ctxT(t), "f", 0)
		if err == nil || !strings.Contains(err.Error(), "truncate exited with status 7") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestFileSystemExistsAndAccess(t *testing.T) {
	f, _ := fsFixture(t, func(c ranCommand) (int, string, string) {
		if c.Args[1] == "here" {
			return 0, "", ""
		}
		return 1, "", ""
	})
	if ok, err := f.Exists(ctxT(t), "here"); err != nil || !ok {
		t.Fatalf("Exists(here)=%v, %v", ok, err)
	}
	if ok, err := f.Exists(ctxT(t), "gone"); err != nil || ok {
		t.Fatalf("Exists(gone)=%v, %v", ok, err)
	}
	if err := f.Access(ctxT(t), "gone"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Access(gone)=%v", err)
	}
}

func TestFileSystemStat(t *testing.T) {
	// size|mode hex|uid|gid|atime|mtime|ctime|birth|nlink|ino|dev|blksize|blocks
	const out = "1234|81a4|1000|1001|1700000100|1700000200|1700000300|0|2|987|64769|4096|8\n"
	f, shell := fsFixture(t, func(ranCommand) (int, string, string) { return 0, out, "" })

	info, err := f.Stat(ctxT(t), "/srv/app/main.go")
	if err != nil {
		t.Fatal(err)
	}
	if got := shell.commands()[0]; got != "stat -L -c "+statFormat+" /srv/app/main.go" {
		t.Fatalf("ran %q", got)
	}
	if info.Name() != "main.go" || info.Size() != 1234 || info.Mode() != 0o644 || info.IsDir() {
		t.Fatalf("name=%q size=%d mode=%v dir=%v", info.Name(), info.Size(), info.Mode(), info.IsDir())
	}
	if !info.ModTime().Equal(time.Unix(1700000200, 0)) {
		t.Fatalf("mtime=%v", info.ModTime())
	}
	st, ok := info.Sys().(*FileStat)
	if !ok {
		t.Fatalf("Sys() is %T, want *FileStat", info.Sys())
	}
	if st.UID != 1000 || st.GID != 1001 || st.Nlink != 2 || st.Ino != 987 || st.Dev != 64769 || st.Blksize != 4096 || st.Blocks != 8 {
		t.Fatalf("stat=%+v", st)
	}
	if !st.Atime.Equal(time.Unix(1700000100, 0)) || !st.Ctime.Equal(time.Unix(1700000300, 0)) || !st.Birthtime.IsZero() {
		t.Fatalf("times: atime=%v ctime=%v birth=%v", st.Atime, st.Ctime, st.Birthtime)
	}

	if _, err := f.Lstat(ctxT(t), "link"); err != nil {
		t.Fatal(err)
	}
	if got := shell.commands()[1]; got != "stat -c "+statFormat+" link" {
		t.Fatalf("Lstat must not follow links: ran %q", got)
	}
}

func TestUnixMode(t *testing.T) {
	tests := []struct {
		raw  uint32
		want fs.FileMode
	}{
		{0o100644, 0o644},
		{0o040755, fs.ModeDir | 0o755},
		{0o120777, fs.ModeSymlink | 0o777},
		{0o060660, fs.ModeDevice | 0o660},
		{0o020620, fs.ModeDevice | fs.ModeCharDevice | 0o620},
		{0o010644, fs.ModeNamedPipe | 0o644},
		{0o140755, fs.ModeSocket | 0o755},
		{0o104755, fs.ModeSetuid | 0o755},
		{0o042770, fs.ModeDir | fs.ModeSetgid | 0o770},
		{0o041777, fs.ModeDir | fs.ModeSticky | 0o777},
	}
	for _, tt := range tests {
		if got := unixMode(tt.raw); got != tt.want {
			t.Errorf("unixMode(%o) = %v, want %v", tt.raw, got, tt.want)
		}
	}
}

func TestFileSystemStatRejectsGarbage(t *testing.T) {
	f, _ := fsFixture(t, func(ranCommand) (int, string, string) { return 0, "not stat output\n", "" })
	if _, err := f.Stat(ctxT(t), "f"); err == nil {
		t.Fatal("want an error for unparseable stat output")
	}
}

func TestFileSystemReadDir(t *testing.T) {
	out := "f|12|644|1700000200.5000000000|zeta.txt\n" +
		"d|4096|755|1700000100.0000000000|alpha\n" +
		"l|7|777|1700000000.0000000000|link\n" +
		"f|3|600|1700000300.0000000000|we|ird name.txt\n"
	f, shell := fsFixture(t, func(ranCommand) (int, string, string) { return 0, out, "" })
	entries, err := f.ReadDir(ctxT(t), "/srv")
	if err != nil {
		t.Fatal(err)
	}
	if got := shell.commands()[0]; got != `find /srv -maxdepth 1 -mindepth 1 -printf `+direntFormat {
		t.Fatalf("ran %q", got)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"alpha", "link", "we|ird name.txt", "zeta.txt"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("names=%q, want %q (sorted, separators in names preserved)", names, want)
	}
	if !entries[0].IsDir() || entries[0].Type() != fs.ModeDir {
		t.Fatalf("alpha should be a directory: %v", entries[0].Type())
	}
	if entries[1].Type() != fs.ModeSymlink {
		t.Fatalf("link should be a symlink: %v", entries[1].Type())
	}
	info, err := entries[3].Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 12 || info.Mode() != 0o644 || info.ModTime().Unix() != 1700000200 {
		t.Fatalf("zeta.txt info: size=%d mode=%v mtime=%v", info.Size(), info.Mode(), info.ModTime())
	}

	t.Run("empty directory", func(t *testing.T) {
		f, _ := fsFixture(t, nil)
		entries, err := f.ReadDir(ctxT(t), "/empty")
		if err != nil || len(entries) != 0 {
			t.Fatalf("entries=%v err=%v", entries, err)
		}
	})
	t.Run("missing directory", func(t *testing.T) {
		f, _ := fsFixture(t, func(ranCommand) (int, string, string) {
			return 1, "", "find: '/nope': No such file or directory\n"
		})
		if _, err := f.ReadDir(ctxT(t), "/nope"); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestFileSystemTextResults(t *testing.T) {
	f, shell := fsFixture(t, func(c ranCommand) (int, string, string) {
		switch c.Cmd {
		case "readlink":
			return 0, "../target\n", ""
		case "realpath":
			return 0, "/srv/target\n", ""
		case "mktemp":
			return 0, "/tmp/job-Ab12Cd\n", ""
		}
		return 1, "", ""
	})
	if got, err := f.Readlink(ctxT(t), "link"); err != nil || got != "../target" {
		t.Fatalf("Readlink=%q, %v", got, err)
	}
	if got, err := f.Realpath(ctxT(t), "link"); err != nil || got != "/srv/target" {
		t.Fatalf("Realpath=%q, %v", got, err)
	}
	if got, err := f.MkdirTemp(ctxT(t), "/tmp/job-"); err != nil || got != "/tmp/job-Ab12Cd" {
		t.Fatalf("MkdirTemp=%q, %v", got, err)
	}
	if got := shell.commands()[2]; got != "mktemp -d /tmp/job-XXXXXX" {
		t.Fatalf("ran %q", got)
	}
}

func TestReadlinkOnNonLinkIsInvalid(t *testing.T) {
	f, _ := fsFixture(t, func(ranCommand) (int, string, string) { return 1, "", "" })
	if _, err := f.Readlink(ctxT(t), "plain.txt"); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("got %v, want fs.ErrInvalid", err)
	}
}

// fileStore backs the file read and write endpoints with a map.
type fileStore struct {
	files map[string]string
	wrote []tarEntry
}

func (s *fileStore) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/fs/read"):
			content, ok := s.files[readBody(t, r)["path"].(string)]
			if !ok {
				apiErr(w, 404, "not_found", "file not found")
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			io.WriteString(w, content)
		case strings.HasSuffix(r.URL.Path, "/fs/write"):
			s.wrote = append(s.wrote, readTarGz(t, r.Body)...)
			writeJSON(w, 200, map[string]any{})
		case strings.HasSuffix(r.URL.Path, "/fs/mkdir"):
			writeJSON(w, 200, map[string]any{})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}
}

func TestFileSystemReadWriteAppend(t *testing.T) {
	store := &fileStore{files: map[string]string{"log.txt": "one\n"}}
	c := newTestClient(t, store.handler(t))
	f := testSandbox(c).FS()

	data, err := f.ReadFile(ctxT(t), "log.txt")
	if err != nil || string(data) != "one\n" {
		t.Fatalf("ReadFile=%q, %v", data, err)
	}
	_, err = f.ReadFile(ctxT(t), "nope.txt")
	var pe *fs.PathError
	if !errors.Is(err, fs.ErrNotExist) || !errors.As(err, &pe) || pe.Path != "nope.txt" {
		t.Fatalf("got %v", err)
	}

	if err := f.WriteFile(ctxT(t), "run.sh", []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.AppendFile(ctxT(t), "log.txt", []byte("two\n")); err != nil {
		t.Fatal(err)
	}
	if err := f.AppendFile(ctxT(t), "new.txt", []byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if err := f.Mkdir(ctxT(t), "dir"); err != nil {
		t.Fatal(err)
	}
	want := []tarEntry{
		{"vercel/sandbox/run.sh", "#!/bin/sh\n", 0o755},
		{"vercel/sandbox/log.txt", "one\ntwo\n", 0o644},
		{"vercel/sandbox/new.txt", "first\n", 0o644},
	}
	if !reflect.DeepEqual(store.wrote, want) {
		t.Fatalf("wrote\n got %+v\nwant %+v", store.wrote, want)
	}
}
