package sandbox

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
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

func TestValidateName(t *testing.T) {
	valid := []string{"alice", "_svc", "a", "dev-team_2", strings.Repeat("a", 32)}
	invalid := []string{"", "Alice", "9lives", "-dash", "a b", "a;rm -rf /", "a$(id)", "root\n", "ünï", strings.Repeat("a", 33)}
	for _, n := range valid {
		if err := validateName(n, "username"); err != nil {
			t.Errorf("%q should be valid: %v", n, err)
		}
	}
	for _, n := range invalid {
		if err := validateName(n, "username"); err == nil {
			t.Errorf("%q should be rejected", n)
		}
	}
}

// userShell answers the identity lookups users rely on.
func userShell(extra func(c ranCommand) (int, string, string, bool)) *fakeShell {
	return &fakeShell{respond: func(c ranCommand) (int, string, string) {
		if extra != nil {
			if exit, out, errOut, ok := extra(c); ok {
				return exit, out, errOut
			}
		}
		switch {
		case c.Cmd == "sh":
			return 0, "vercel-sandbox\nvercel-sandbox\n", ""
		case c.Cmd == "id":
			return 0, c.Args[1] + "\n", ""
		}
		return 0, "", ""
	}}
}

func TestCreateUser(t *testing.T) {
	shell := userShell(nil)
	c := newTestClient(t, shell.handler(t))
	u, err := testSandbox(c).CreateUser(ctxT(t), "alice")
	if err != nil {
		t.Fatal(err)
	}
	if u.Username() != "alice" || u.HomeDir() != "/home/alice" {
		t.Fatalf("user=%s home=%s", u.Username(), u.HomeDir())
	}
	want := []string{
		"sh -c id -un; id -gn",
		"sudo: useradd -m -s /bin/bash alice",
		"sudo: chown alice:vercel-sandbox /home/alice",
		"sudo: chmod 770 /home/alice",
	}
	if got := shell.commands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ran\n got %q\nwant %q", got, want)
	}
}

func TestCreateUserFailures(t *testing.T) {
	t.Run("name taken", func(t *testing.T) {
		shell := userShell(func(c ranCommand) (int, string, string, bool) {
			return 9, "", "useradd: user 'alice' already exists\n", c.Cmd == "useradd"
		})
		c := newTestClient(t, shell.handler(t))
		_, err := testSandbox(c).CreateUser(ctxT(t), "alice")
		if !errors.Is(err, ErrUserAlreadyExists) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("other useradd failure", func(t *testing.T) {
		shell := userShell(func(c ranCommand) (int, string, string, bool) {
			return 1, "", "useradd: cannot lock /etc/passwd\n", c.Cmd == "useradd"
		})
		c := newTestClient(t, shell.handler(t))
		_, err := testSandbox(c).CreateUser(ctxT(t), "alice")
		if err == nil || errors.Is(err, ErrUserAlreadyExists) || !strings.Contains(err.Error(), "cannot lock") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("invalid name makes no request", func(t *testing.T) {
		shell := userShell(nil)
		c := newTestClient(t, shell.handler(t))
		if _, err := testSandbox(c).CreateUser(ctxT(t), "a; rm -rf /"); err == nil {
			t.Fatal("want an error")
		}
		if len(shell.commands()) != 0 {
			t.Fatalf("ran %q", shell.commands())
		}
	})
}

func TestDefaultUserIsCached(t *testing.T) {
	shell := userShell(nil)
	c := newTestClient(t, shell.handler(t))
	sb := testSandbox(c)
	for range 3 {
		info, err := sb.DefaultUser(ctxT(t))
		if err != nil || info != (UserInfo{Username: "vercel-sandbox", Group: "vercel-sandbox"}) {
			t.Fatalf("info=%+v err=%v", info, err)
		}
	}
	if n := len(shell.commands()); n != 1 {
		t.Fatalf("looked up %d times, want 1", n)
	}
}

func TestUserCommandWrapping(t *testing.T) {
	shell := userShell(nil)
	c := newTestClient(t, shell.handler(t))
	sb := testSandbox(c)
	alice, err := sb.AsUser("alice")
	if err != nil {
		t.Fatal(err)
	}
	root, _ := sb.AsUser("root")
	if root.HomeDir() != "/root" {
		t.Fatalf("root home=%s", root.HomeDir())
	}

	script := `cd "$1" || exit 1; shift; exec "$@"`
	tests := []struct {
		name   string
		user   *User
		params RunCommandParams
		want   ranCommand
	}{
		{
			"runs from the home directory by default",
			alice, RunCommandParams{Cmd: "ls", Args: []string{"-la"}},
			ranCommand{Cmd: "sudo", Args: []string{"-u", "alice", "--", "bash", "-c", script, "bash", "/home/alice", "ls", "-la"}},
		},
		{
			"cwd and env become arguments, never shell text",
			alice, RunCommandParams{Cmd: "make", Cwd: "/srv/my app", Env: map[string]string{"B": "2", "A": "x; rm -rf /"}},
			ranCommand{Cmd: "sudo", Args: []string{"-u", "alice", "--", "bash", "-c", script, "bash", "/srv/my app", "env", "A=x; rm -rf /", "B=2", "make"}},
		},
		{
			"sudo runs as root, unwrapped",
			alice, RunCommandParams{Cmd: "apt-get", Args: []string{"update"}, Sudo: true},
			ranCommand{Cmd: "apt-get", Args: []string{"update"}, Sudo: true},
		},
		{
			"root's home is /root",
			root, RunCommandParams{Cmd: "whoami"},
			ranCommand{Cmd: "sudo", Args: []string{"-u", "root", "--", "bash", "-c", script, "bash", "/root", "whoami"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := len(shell.ran)
			if _, err := tt.user.RunCommand(ctxT(t), tt.params); err != nil {
				t.Fatal(err)
			}
			if got := shell.ran[before]; !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("ran\n got %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

func TestUserWriteFilesHandsOverOwnership(t *testing.T) {
	store := &fileStore{}
	shell := userShell(func(c ranCommand) (int, string, string, bool) {
		return 0, "alice\n", "", c.Cmd == "id"
	})
	shell.other = store.handler(t)
	c := newTestClient(t, shell.handler(t))
	alice, _ := testSandbox(c).AsUser("alice")

	err := alice.WriteFiles(ctxT(t), []File{
		{Path: "notes.txt", Content: []byte("n")},
		{Path: "data/cfg/app.json", Content: []byte("{}")},
		{Path: "/opt/tool/run", Content: []byte("x"), Mode: 0o755},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantFiles := []tarEntry{
		{"home/alice/notes.txt", "n", 0o644},
		{"home/alice/data/cfg/app.json", "{}", 0o644},
		{"opt/tool/run", "x", 0o755},
	}
	if !reflect.DeepEqual(store.wrote, wantFiles) {
		t.Fatalf("wrote\n got %+v\nwant %+v", store.wrote, wantFiles)
	}
	want := []string{
		"id -gn alice",
		"sudo: chown alice:alice /home/alice/notes.txt /home/alice/data/cfg/app.json /opt/tool/run",
		"sh -c id -un; id -gn",
		// Only directories under the home directory are handed over.
		"sudo: chown alice:vercel-sandbox /home/alice/data /home/alice/data/cfg",
		"sudo: chmod 770 /home/alice/data /home/alice/data/cfg",
	}
	if got := shell.commands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ran\n got %q\nwant %q", got, want)
	}
}

func TestUserWriteFilesWithNothingDoesNothing(t *testing.T) {
	shell := userShell(nil)
	c := newTestClient(t, shell.handler(t))
	alice, _ := testSandbox(c).AsUser("alice")
	if err := alice.WriteFiles(ctxT(t), nil); err != nil {
		t.Fatal(err)
	}
	if len(shell.commands()) != 0 {
		t.Fatalf("ran %q", shell.commands())
	}
}

func TestUserReadFile(t *testing.T) {
	// base64 wraps at 76 columns; the decoder must cope with line breaks.
	content := strings.Repeat("secret data ", 20)
	encoded := base64.StdEncoding.EncodeToString([]byte(content))
	wrapped := encoded[:76] + "\n" + encoded[76:152] + "\n" + encoded[152:] + "\n"

	shell := userShell(func(c ranCommand) (int, string, string, bool) {
		if c.Cmd != "sudo" {
			return 0, "", "", false
		}
		path := c.Args[len(c.Args)-1]
		if strings.HasSuffix(path, "missing.txt") {
			return 1, "", "base64: " + path + ": No such file or directory\n", true
		}
		if strings.HasSuffix(path, "locked.txt") {
			return 1, "", "base64: " + path + ": Permission denied\n", true
		}
		return 0, wrapped, "", true
	})
	c := newTestClient(t, shell.handler(t))
	alice, _ := testSandbox(c).AsUser("alice")

	data, err := alice.ReadFileBytes(ctxT(t), ReadFileParams{Path: "secret.txt"})
	if err != nil || string(data) != content {
		t.Fatalf("got %q, %v", data, err)
	}
	if last := shell.ran[len(shell.ran)-1]; last.Args[len(last.Args)-1] != "/home/alice/secret.txt" || last.Args[len(last.Args)-2] != "base64" {
		t.Fatalf("a relative path must resolve against the home directory: %v", last.Args)
	}
	if _, err := alice.ReadFileBytes(ctxT(t), ReadFileParams{Path: "f.txt", Cwd: "/srv"}); err != nil {
		t.Fatal(err)
	}
	if last := shell.ran[len(shell.ran)-1]; last.Args[len(last.Args)-1] != "/srv/f.txt" {
		t.Fatalf("Cwd not honoured: %v", last.Args)
	}

	if _, err := alice.ReadFileBytes(ctxT(t), ReadFileParams{Path: "missing.txt"}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("got %v, want fs.ErrNotExist", err)
	}
	_, err = alice.ReadFileBytes(ctxT(t), ReadFileParams{Path: "locked.txt"})
	if err == nil || errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("got %v", err)
	}
}

func TestUserMkDir(t *testing.T) {
	store := &fileStore{}
	shell := userShell(nil)
	shell.other = store.handler(t)
	c := newTestClient(t, shell.handler(t))
	alice, _ := testSandbox(c).AsUser("alice")
	if err := alice.MkDir(ctxT(t), "a/b"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"sh -c id -un; id -gn",
		"sudo: chown alice:vercel-sandbox /home/alice/a/b /home/alice/a",
		"sudo: chmod 770 /home/alice/a/b /home/alice/a",
	}
	if got := shell.commands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ran\n got %q\nwant %q", got, want)
	}
}

func TestGroups(t *testing.T) {
	shell := userShell(nil)
	c := newTestClient(t, shell.handler(t))
	sb := testSandbox(c)

	g, err := sb.CreateGroup(ctxT(t), "devs")
	if err != nil {
		t.Fatal(err)
	}
	if *g != (Group{Name: "devs", SharedDir: "/shared/devs"}) {
		t.Fatalf("group=%+v", g)
	}
	alice, _ := sb.AsUser("alice")
	if err := alice.AddToGroup(ctxT(t), "devs"); err != nil {
		t.Fatal(err)
	}
	if err := alice.RemoveFromGroup(ctxT(t), "devs"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"sh -c id -un; id -gn",
		"sudo: groupadd devs",
		"sudo: mkdir -p /shared/devs",
		"sudo: chown vercel-sandbox:devs /shared/devs",
		"sudo: chmod 2770 /shared/devs",
		"sudo: usermod -aG devs alice",
		"sudo: gpasswd -d alice devs",
	}
	if got := shell.commands(); !reflect.DeepEqual(got, want) {
		t.Fatalf("ran\n got %q\nwant %q", got, want)
	}

	if err := sb.AddUserToGroup(ctxT(t), "alice", "Bad Group"); err == nil {
		t.Fatal("an invalid group name must be rejected")
	}
	if _, err := sb.CreateGroup(ctxT(t), "$(reboot)"); err == nil {
		t.Fatal("an invalid group name must be rejected")
	}
}

func TestGroupStepFailureStops(t *testing.T) {
	shell := userShell(func(c ranCommand) (int, string, string, bool) {
		return 1, "", "groupadd: group 'devs' already exists\n", c.Cmd == "groupadd"
	})
	c := newTestClient(t, shell.handler(t))
	_, err := testSandbox(c).CreateGroup(ctxT(t), "devs")
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("got %v", err)
	}
	if n := len(shell.commands()); n != 2 {
		t.Fatalf("ran %q; nothing should follow the failed step", shell.commands())
	}
}

func TestAncestorDirsUnderHome(t *testing.T) {
	u := &User{username: "alice", homeDir: "/home/alice"}
	got := u.ancestorDirsUnderHome([]string{"/home/alice/a/b/c.txt", "/home/alice/a/d.txt", "/home/alice/top.txt", "/etc/x/y", "/home/alicia/z/f"})
	want := []string{"/home/alice/a", "/home/alice/a/b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestUserStartCommandFSAndDownload(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString([]byte("report"))
	var started []map[string]any
	shell := userShell(func(c ranCommand) (int, string, string, bool) {
		if c.Cmd == "sudo" && c.Args[len(c.Args)-2] == "base64" {
			return 0, encoded + "\n", "", true
		}
		return 0, "", "", false
	})
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		// A started (not awaited) command answers with JSON, not a stream.
		if strings.HasSuffix(r.URL.Path, "/cmd") && r.Header.Get("X-Test-Start") == "" {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			json.Unmarshal(raw, &body)
			if body["wait"] != true {
				started = append(started, body)
				writeJSON(w, 200, map[string]any{"command": commandJSON("cmd_bg", nil)})
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		shell.handler(t)(w, r)
	})
	alice, _ := testSandbox(c).AsUser("alice")

	cmd, err := alice.StartCommand(ctxT(t), RunCommandParams{Cmd: "sleep", Args: []string{"60"}})
	if err != nil || cmd.ID != "cmd_bg" {
		t.Fatalf("cmd=%+v err=%v", cmd, err)
	}
	if len(started) != 1 || started[0]["command"] != "sudo" {
		t.Fatalf("a started command must be wrapped to run as the user: %v", started)
	}
	if _, err := alice.StartCommand(ctxT(t), RunCommandParams{Cmd: "reboot", Sudo: true}); err != nil {
		t.Fatal(err)
	}
	if started[1]["command"] != "reboot" || started[1]["sudo"] != true {
		t.Fatalf("sudo must bypass the wrapper: %v", started[1])
	}

	rc, err := alice.ReadFile(ctxT(t), ReadFileParams{Path: "r.txt"})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "report" {
		t.Fatalf("got %q", data)
	}
	dst := filepath.Join(t.TempDir(), "r.txt")
	if _, err := alice.DownloadFile(ctxT(t), ReadFileParams{Path: "r.txt"}, dst, DownloadOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "report" {
		t.Fatalf("downloaded %q", got)
	}

	// The user's file-system view runs its commands as the user.
	if _, err := alice.FS().Exists(ctxT(t), "x"); err != nil {
		t.Fatal(err)
	}
	last := shell.ran[len(shell.ran)-1]
	if last.Cmd != "sudo" || last.Args[1] != "alice" || !reflect.DeepEqual(last.Args[len(last.Args)-3:], []string{"test", "-e", "x"}) {
		t.Fatalf("ran %+v", last)
	}
	if NewFileSystem(alice) == nil {
		t.Fatal("NewFileSystem returned nil")
	}
}
