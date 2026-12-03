package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var validName = regexp.MustCompile(`^[a-z_][a-z0-9_-]*$`)

const maxNameLength = 32

// validateName checks a Linux user or group name. Names are passed to
// commands inside the sandbox, so anything outside the safe alphabet is
// rejected.
func validateName(name, kind string) error {
	switch {
	case name == "":
		return fmt.Errorf("sandbox: invalid %s: must not be empty", kind)
	case len(name) > maxNameLength:
		return fmt.Errorf("sandbox: invalid %s %q: must be at most %d characters", kind, name, maxNameLength)
	case !validName.MatchString(name):
		return fmt.Errorf("sandbox: invalid %s %q: must match %s (lowercase letters, digits, hyphens, underscores)", kind, name, validName)
	}
	return nil
}

// UserInfo names a Linux user and its primary group.
type UserInfo struct {
	Username string
	Group    string
}

// runChecked runs a command and turns a non-zero exit into an error that
// starts with what and carries the command's stderr.
func runChecked(ctx context.Context, ec ExecutionContext, what string, params RunCommandParams) (*CommandFinished, error) {
	res, err := ec.RunCommand(ctx, params)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		stderr, _ := res.Stderr(ctx)
		return res, fmt.Errorf("sandbox: %s: %s", what, strings.TrimSpace(stderr))
	}
	return res, nil
}

// DefaultUser returns the user that commands run as by default. The answer
// is cached after the first successful call.
func (sb *Sandbox) DefaultUser(ctx context.Context) (UserInfo, error) {
	sb.mu.Lock()
	cached := sb.defaultUser
	sb.mu.Unlock()
	if cached != nil {
		return *cached, nil
	}
	res, err := runChecked(ctx, sb, "failed to resolve the default sandbox user", RunCommandParams{Cmd: "sh", Args: []string{"-c", "id -un; id -gn"}})
	if err != nil {
		return UserInfo{}, err
	}
	stdout, err := res.Stdout(ctx)
	if err != nil {
		return UserInfo{}, err
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) < 2 || lines[0] == "" || lines[1] == "" {
		return UserInfo{}, fmt.Errorf("sandbox: failed to resolve the default sandbox user (got %q)", strings.TrimSpace(stdout))
	}
	info := UserInfo{Username: lines[0], Group: lines[1]}
	sb.mu.Lock()
	sb.defaultUser = &info
	sb.mu.Unlock()
	return info, nil
}

// CreateUser creates a Linux user with a home directory under /home and
// returns a handle that acts as that user. The home directory is group-owned
// by the default user's group, so files can still be transferred into it.
// If the name is taken, the error satisfies
// errors.Is(err, ErrUserAlreadyExists).
func (sb *Sandbox) CreateUser(ctx context.Context, username string) (*User, error) {
	if err := validateName(username, "username"); err != nil {
		return nil, err
	}
	def, err := sb.DefaultUser(ctx)
	if err != nil {
		return nil, err
	}
	res, err := runChecked(ctx, sb, fmt.Sprintf("failed to create user %q", username),
		RunCommandParams{Cmd: "useradd", Args: []string{"-m", "-s", "/bin/bash", username}, Sudo: true})
	if err != nil {
		// useradd exits with 9 when the name is already in use.
		if res != nil && res.ExitCode == 9 {
			return nil, fmt.Errorf("%w: %q", ErrUserAlreadyExists, username)
		}
		return nil, err
	}
	home := "/home/" + username
	if _, err := runChecked(ctx, sb, "failed to set ownership on "+home,
		RunCommandParams{Cmd: "chown", Args: []string{username + ":" + def.Group, home}, Sudo: true}); err != nil {
		return nil, err
	}
	// Owner and the default user's group get full access; others none.
	if _, err := runChecked(ctx, sb, "failed to set permissions on "+home,
		RunCommandParams{Cmd: "chmod", Args: []string{"770", home}, Sudo: true}); err != nil {
		return nil, err
	}
	return &User{sb: sb, username: username, homeDir: home}, nil
}

// AsUser returns a handle that acts as an existing user, such as "root".
func (sb *Sandbox) AsUser(username string) (*User, error) {
	if err := validateName(username, "username"); err != nil {
		return nil, err
	}
	home := "/home/" + username
	if username == "root" {
		home = "/root"
	}
	return &User{sb: sb, username: username, homeDir: home}, nil
}

// Group is a Linux group created with [Sandbox.CreateGroup].
type Group struct {
	Name string
	// SharedDir is a directory the group's members can all write to.
	SharedDir string
}

// CreateGroup creates a Linux group and a shared directory for it at
// /shared/<name>, with the setgid bit so new files inherit the group.
func (sb *Sandbox) CreateGroup(ctx context.Context, name string) (*Group, error) {
	if err := validateName(name, "group name"); err != nil {
		return nil, err
	}
	def, err := sb.DefaultUser(ctx)
	if err != nil {
		return nil, err
	}
	dir := "/shared/" + name
	steps := []struct {
		what string
		cmd  string
		args []string
	}{
		{fmt.Sprintf("failed to create group %q", name), "groupadd", []string{name}},
		{"failed to create shared directory " + dir, "mkdir", []string{"-p", dir}},
		{"failed to set ownership on " + dir, "chown", []string{def.Username + ":" + name, dir}},
		{"failed to set permissions on " + dir, "chmod", []string{"2770", dir}},
	}
	for _, s := range steps {
		if _, err := runChecked(ctx, sb, s.what, RunCommandParams{Cmd: s.cmd, Args: s.args, Sudo: true}); err != nil {
			return nil, err
		}
	}
	return &Group{Name: name, SharedDir: dir}, nil
}

// AddUserToGroup adds a user to a supplementary group.
func (sb *Sandbox) AddUserToGroup(ctx context.Context, username, group string) error {
	if err := validateName(username, "username"); err != nil {
		return err
	}
	if err := validateName(group, "group name"); err != nil {
		return err
	}
	_, err := runChecked(ctx, sb, fmt.Sprintf("failed to add %q to group %q", username, group),
		RunCommandParams{Cmd: "usermod", Args: []string{"-aG", group, username}, Sudo: true})
	return err
}

// RemoveUserFromGroup removes a user from a group.
func (sb *Sandbox) RemoveUserFromGroup(ctx context.Context, username, group string) error {
	if err := validateName(username, "username"); err != nil {
		return err
	}
	if err := validateName(group, "group name"); err != nil {
		return err
	}
	_, err := runChecked(ctx, sb, fmt.Sprintf("failed to remove %q from group %q", username, group),
		RunCommandParams{Cmd: "gpasswd", Args: []string{"-d", username, group}, Sudo: true})
	return err
}

// User runs commands and moves files as one Linux user inside a sandbox.
// Relative paths are resolved against the user's home directory. It is safe
// for concurrent use.
type User struct {
	sb       *Sandbox
	username string
	homeDir  string

	mu           sync.Mutex
	primaryGroup string
}

// Username is the user's login name.
func (u *User) Username() string { return u.username }

// HomeDir is the user's home directory.
func (u *User) HomeDir() string { return u.homeDir }

// FS returns a file-system view that acts with this user's permissions.
func (u *User) FS() *FileSystem { return &FileSystem{ec: u} }

// wrap rewrites a command to run as the user, from cwd.
//
// The directory cannot be set through the API's cwd (the backend changes
// directory before exec, and sudo cannot start from a 770 home directory),
// nor through sudo --chdir (the sandbox's sudoers policy forbids it). So the
// command runs under a small bash wrapper that changes directory first. The
// directory, command, arguments and environment are passed as separate
// arguments, never spliced into the script, so nothing is re-parsed by the
// shell.
func (u *User) wrap(params RunCommandParams) RunCommandParams {
	cwd := params.Cwd
	if cwd == "" {
		cwd = u.homeDir
	}
	args := []string{"-u", u.username, "--", "bash", "-c", `cd "$1" || exit 1; shift; exec "$@"`, "bash", cwd}
	if len(params.Env) > 0 {
		keys := make([]string, 0, len(params.Env))
		for k := range params.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		args = append(args, "env")
		for _, k := range keys {
			args = append(args, k+"="+params.Env[k])
		}
	}
	args = append(args, params.Cmd)
	args = append(args, params.Args...)

	wrapped := params
	wrapped.Cmd, wrapped.Args = "sudo", args
	wrapped.Cwd, wrapped.Env, wrapped.Sudo = "", nil, false
	return wrapped
}

// RunCommand runs a command as the user and waits for it to exit. With
// params.Sudo the command runs as root instead.
func (u *User) RunCommand(ctx context.Context, params RunCommandParams) (*CommandFinished, error) {
	if params.Sudo {
		return u.sb.RunCommand(ctx, params)
	}
	return u.sb.RunCommand(ctx, u.wrap(params))
}

// StartCommand starts a command as the user without waiting for it.
func (u *User) StartCommand(ctx context.Context, params RunCommandParams) (*Command, error) {
	if params.Sudo {
		return u.sb.StartCommand(ctx, params)
	}
	return u.sb.StartCommand(ctx, u.wrap(params))
}

func (u *User) resolve(p string) string {
	if strings.HasPrefix(p, "/") {
		return p
	}
	return u.homeDir + "/" + p
}

// WriteFiles writes files and hands them to the user. Directories created
// along the way under the home directory are owned by the user and kept
// accessible to the default user's group, like the home directory itself.
func (u *User) WriteFiles(ctx context.Context, files []File) error {
	if len(files) == 0 {
		return nil
	}
	abs := make([]File, len(files))
	paths := make([]string, len(files))
	for i, f := range files {
		f.Path = u.resolve(f.Path)
		abs[i], paths[i] = f, f.Path
	}
	if err := u.sb.WriteFiles(ctx, abs); err != nil {
		return err
	}
	group, err := u.group(ctx)
	if err != nil {
		return err
	}
	if err := u.chown(ctx, paths, u.username+":"+group); err != nil {
		return err
	}
	return u.shareDirs(ctx, u.ancestorDirsUnderHome(paths))
}

// shareDirs gives directories to the user while keeping them reachable by
// the default user, through which files are transferred.
func (u *User) shareDirs(ctx context.Context, dirs []string) error {
	if len(dirs) == 0 {
		return nil
	}
	def, err := u.sb.DefaultUser(ctx)
	if err != nil {
		return err
	}
	if err := u.chown(ctx, dirs, u.username+":"+def.Group); err != nil {
		return err
	}
	_, err = runChecked(ctx, u.sb, "failed to set permissions on "+strings.Join(dirs, ", "),
		RunCommandParams{Cmd: "chmod", Args: append([]string{"770"}, dirs...), Sudo: true})
	return err
}

func (u *User) chown(ctx context.Context, paths []string, ownership string) error {
	_, err := runChecked(ctx, u.sb, "failed to set ownership on "+strings.Join(paths, ", "),
		RunCommandParams{Cmd: "chown", Args: append([]string{ownership}, paths...), Sudo: true})
	return err
}

// group returns the user's primary group, cached after the first success.
func (u *User) group(ctx context.Context) (string, error) {
	u.mu.Lock()
	cached := u.primaryGroup
	u.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	what := fmt.Sprintf("failed to resolve the primary group of %q", u.username)
	res, err := runChecked(ctx, u.sb, what, RunCommandParams{Cmd: "id", Args: []string{"-gn", u.username}})
	if err != nil {
		return "", err
	}
	stdout, err := res.Stdout(ctx)
	if err != nil {
		return "", err
	}
	group := strings.TrimSpace(stdout)
	if group == "" {
		return "", fmt.Errorf("sandbox: %s", what)
	}
	u.mu.Lock()
	u.primaryGroup = group
	u.mu.Unlock()
	return group, nil
}

// ancestorDirsUnderHome lists the directories between the home directory
// and each path, excluding the home directory itself.
func (u *User) ancestorDirsUnderHome(paths []string) []string {
	seen := map[string]bool{}
	var dirs []string
	prefix := u.homeDir + "/"
	for _, p := range paths {
		dir := p[:max(strings.LastIndex(p, "/"), 0)]
		for len(dir) > len(u.homeDir) && strings.HasPrefix(dir, prefix) {
			if !seen[dir] {
				seen[dir] = true
				dirs = append(dirs, dir)
			}
			dir = dir[:strings.LastIndex(dir, "/")]
		}
	}
	sort.Strings(dirs)
	return dirs
}

// ReadFileBytes reads a file with the user's permissions.
func (u *User) ReadFileBytes(ctx context.Context, file ReadFileParams) ([]byte, error) {
	p := file.Path
	if !strings.HasPrefix(p, "/") {
		cwd := file.Cwd
		if cwd == "" {
			cwd = u.homeDir
		}
		p = cwd + "/" + p
	}
	res, err := u.RunCommand(ctx, RunCommandParams{Cmd: "base64", Args: []string{p}})
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		stderr, _ := res.Stderr(ctx)
		if strings.Contains(strings.ToLower(stderr), "no such file or directory") {
			return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
		}
		return nil, fmt.Errorf("sandbox: failed to read %s: %s", p, strings.TrimSpace(stderr))
	}
	stdout, err := res.Stdout(ctx)
	if err != nil {
		return nil, err
	}
	// base64 wraps its output; drop the line breaks before decoding.
	clean := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, stdout)
	data, err := base64.StdEncoding.DecodeString(clean)
	if err != nil {
		return nil, fmt.Errorf("sandbox: failed to read %s: %w", p, err)
	}
	return data, nil
}

// ReadFile opens a file with the user's permissions. The content is read
// into memory first.
func (u *User) ReadFile(ctx context.Context, file ReadFileParams) (io.ReadCloser, error) {
	data, err := u.ReadFileBytes(ctx, file)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

// DownloadFile copies a file the user can read to dst on the local disk and
// returns dst as an absolute path.
func (u *User) DownloadFile(ctx context.Context, src ReadFileParams, dst string, opts DownloadOptions) (string, error) {
	return downloadFile(ctx, u, src, dst, opts)
}

// MkDir creates a directory owned by the user.
func (u *User) MkDir(ctx context.Context, path string) error {
	abs := u.resolve(path)
	if err := u.sb.MkDir(ctx, abs); err != nil {
		return err
	}
	return u.shareDirs(ctx, append([]string{abs}, u.ancestorDirsUnderHome([]string{abs})...))
}

// AddToGroup adds the user to a supplementary group.
func (u *User) AddToGroup(ctx context.Context, group string) error {
	return u.sb.AddUserToGroup(ctx, u.username, group)
}

// RemoveFromGroup removes the user from a group.
func (u *User) RemoveFromGroup(ctx context.Context, group string) error {
	return u.sb.RemoveUserFromGroup(ctx, u.username, group)
}
