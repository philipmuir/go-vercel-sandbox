package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"time"
)

// FileSystem offers the operations of package os on the files of a sandbox.
// It is built on commands run inside the sandbox (stat, find, rm and so on),
// so it needs a running session and the usual coreutils in the image.
//
// Failures are reported as *[fs.PathError]. A missing file satisfies
// errors.Is(err, fs.ErrNotExist).
type FileSystem struct {
	ec ExecutionContext
}

// NewFileSystem returns a file-system view over any execution context, for
// example a [User] to act with that user's permissions.
func NewFileSystem(ec ExecutionContext) *FileSystem { return &FileSystem{ec: ec} }

// cmdError is the detail of a failed file-system command.
type cmdError struct{ stderr string }

func (e *cmdError) Error() string { return e.stderr }

func pathError(op, path string, err error) error {
	return &fs.PathError{Op: op, Path: path, Err: err}
}

// run executes a command and classifies a non-zero exit from its stderr.
func (f *FileSystem) run(ctx context.Context, op, path string, cmd string, args ...string) (string, error) {
	res, err := f.ec.RunCommand(ctx, RunCommandParams{Cmd: cmd, Args: args})
	if err != nil {
		return "", err
	}
	stdout, err := res.Stdout(ctx)
	if err != nil {
		return "", err
	}
	if res.ExitCode == 0 {
		return stdout, nil
	}
	stderr, err := res.Stderr(ctx)
	if err != nil {
		return "", err
	}
	stderr = strings.TrimSpace(stderr)
	switch {
	case strings.Contains(stderr, "No such file or directory"):
		return "", pathError(op, path, fs.ErrNotExist)
	case strings.Contains(stderr, "File exists"):
		return "", pathError(op, path, fs.ErrExist)
	case strings.Contains(stderr, "Permission denied"), strings.Contains(stderr, "Operation not permitted"):
		return "", pathError(op, path, fs.ErrPermission)
	case stderr == "":
		stderr = fmt.Sprintf("%s exited with status %d", cmd, res.ExitCode)
	}
	return "", pathError(op, path, &cmdError{stderr: stderr})
}

// ReadFile reads the named file.
func (f *FileSystem) ReadFile(ctx context.Context, name string) ([]byte, error) {
	data, err := f.ec.ReadFileBytes(ctx, ReadFileParams{Path: name})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, pathError("open", name, fs.ErrNotExist)
	}
	return data, err
}

// WriteFile writes data to the named file, creating it and its parent
// directories as needed, and replacing any existing content. A zero perm
// means 0o644.
func (f *FileSystem) WriteFile(ctx context.Context, name string, data []byte, perm fs.FileMode) error {
	return f.ec.WriteFiles(ctx, []File{{Path: name, Content: data, Mode: perm}})
}

// AppendFile appends data to the named file, creating it if needed. It is
// not atomic: the file is read, extended and written back.
func (f *FileSystem) AppendFile(ctx context.Context, name string, data []byte) error {
	existing, err := f.ec.ReadFileBytes(ctx, ReadFileParams{Path: name})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return f.ec.WriteFiles(ctx, []File{{Path: name, Content: append(existing, data...)}})
}

// Mkdir creates a single directory.
func (f *FileSystem) Mkdir(ctx context.Context, name string) error {
	return f.ec.MkDir(ctx, name)
}

// MkdirAll creates a directory along with any missing parents.
func (f *FileSystem) MkdirAll(ctx context.Context, name string) error {
	_, err := f.run(ctx, "mkdir", name, "mkdir", "-p", name)
	return err
}

// direntFormat prints type, size, permission bits, mtime and name. The name
// is last so that it may contain the separator.
const direntFormat = `%y|%s|%m|%T@|%f\n`

// ReadDir lists a directory, sorted by name. Each entry already carries its
// file info, so [fs.DirEntry.Info] does no I/O.
func (f *FileSystem) ReadDir(ctx context.Context, name string) ([]fs.DirEntry, error) {
	stdout, err := f.run(ctx, "readdir", name, "find", name, "-maxdepth", "1", "-mindepth", "1", "-printf", direntFormat)
	if err != nil {
		return nil, err
	}
	var entries []fs.DirEntry
	for _, line := range strings.Split(stdout, "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 5)
		if len(parts) != 5 {
			return nil, pathError("readdir", name, fmt.Errorf("unexpected find output %q", line))
		}
		size, _ := strconv.ParseInt(parts[1], 10, 64)
		perm, _ := strconv.ParseUint(parts[2], 8, 32)
		mtime, _ := strconv.ParseFloat(parts[3], 64)
		entries = append(entries, &fileInfo{
			name:    parts[4],
			size:    size,
			mode:    findTypeMode(parts[0]) | fs.FileMode(perm)&fs.ModePerm,
			modTime: floatTime(mtime),
		})
	}
	sortEntries(entries)
	return entries, nil
}

func sortEntries(entries []fs.DirEntry) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0 && entries[j-1].Name() > entries[j].Name(); j-- {
			entries[j-1], entries[j] = entries[j], entries[j-1]
		}
	}
}

func findTypeMode(t string) fs.FileMode {
	switch t {
	case "d":
		return fs.ModeDir
	case "l":
		return fs.ModeSymlink
	case "b":
		return fs.ModeDevice
	case "c":
		return fs.ModeDevice | fs.ModeCharDevice
	case "p":
		return fs.ModeNamedPipe
	case "s":
		return fs.ModeSocket
	}
	return 0
}

func floatTime(seconds float64) time.Time {
	sec := int64(seconds)
	return time.Unix(sec, int64((seconds-float64(sec))*1e9))
}

// statFormat is size|raw mode (hex)|uid|gid|atime|mtime|ctime|birth|nlink|inode|dev|blksize|blocks.
const statFormat = "%s|%f|%u|%g|%X|%Y|%Z|%W|%h|%i|%d|%B|%b"

// Stat describes the named file, following symbolic links. The result's Sys
// method returns a *[FileStat].
func (f *FileSystem) Stat(ctx context.Context, name string) (fs.FileInfo, error) {
	stdout, err := f.run(ctx, "stat", name, "stat", "-L", "-c", statFormat, name)
	if err != nil {
		return nil, err
	}
	return parseStat("stat", name, stdout)
}

// Lstat describes the named file without following a final symbolic link.
func (f *FileSystem) Lstat(ctx context.Context, name string) (fs.FileInfo, error) {
	stdout, err := f.run(ctx, "lstat", name, "stat", "-c", statFormat, name)
	if err != nil {
		return nil, err
	}
	return parseStat("lstat", name, stdout)
}

// FileStat is the Unix detail behind a file info, from [fs.FileInfo.Sys].
type FileStat struct {
	Dev, Ino, Nlink uint64
	UID, GID        uint32
	Blksize, Blocks int64
	Atime, Ctime    time.Time
	Birthtime       time.Time // zero when the file system does not record it
	RawMode         uint32    // st_mode, including the file type bits
}

func parseStat(op, name, stdout string) (fs.FileInfo, error) {
	parts := strings.Split(strings.TrimSpace(stdout), "|")
	if len(parts) != 13 {
		return nil, pathError(op, name, fmt.Errorf("unexpected stat output %q", strings.TrimSpace(stdout)))
	}
	num := func(i int) int64 { n, _ := strconv.ParseInt(parts[i], 10, 64); return n }
	unixTime := func(i int) time.Time {
		v, _ := strconv.ParseFloat(parts[i], 64)
		if v <= 0 {
			return time.Time{}
		}
		return floatTime(v)
	}
	raw, _ := strconv.ParseUint(parts[1], 16, 32)
	base := name
	if i := strings.LastIndex(strings.TrimRight(name, "/"), "/"); i >= 0 {
		base = strings.TrimRight(name, "/")[i+1:]
	}
	if base == "" {
		base = "/"
	}
	return &fileInfo{
		name:    base,
		size:    num(0),
		mode:    unixMode(uint32(raw)),
		modTime: unixTime(5),
		sys: &FileStat{
			Dev: uint64(num(10)), Ino: uint64(num(9)), Nlink: uint64(num(8)),
			UID: uint32(num(2)), GID: uint32(num(3)),
			Blksize: num(11), Blocks: num(12),
			Atime: unixTime(4), Ctime: unixTime(6), Birthtime: unixTime(7),
			RawMode: uint32(raw),
		},
	}, nil
}

// unixMode converts a Unix st_mode to a Go file mode.
func unixMode(raw uint32) fs.FileMode {
	mode := fs.FileMode(raw & 0o777)
	switch raw & 0o170000 {
	case 0o040000:
		mode |= fs.ModeDir
	case 0o120000:
		mode |= fs.ModeSymlink
	case 0o060000:
		mode |= fs.ModeDevice
	case 0o020000:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case 0o010000:
		mode |= fs.ModeNamedPipe
	case 0o140000:
		mode |= fs.ModeSocket
	}
	if raw&0o4000 != 0 {
		mode |= fs.ModeSetuid
	}
	if raw&0o2000 != 0 {
		mode |= fs.ModeSetgid
	}
	if raw&0o1000 != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}

// fileInfo implements fs.FileInfo and fs.DirEntry.
type fileInfo struct {
	name    string
	size    int64
	mode    fs.FileMode
	modTime time.Time
	sys     *FileStat
}

func (i *fileInfo) Name() string               { return i.name }
func (i *fileInfo) Size() int64                { return i.size }
func (i *fileInfo) Mode() fs.FileMode          { return i.mode }
func (i *fileInfo) ModTime() time.Time         { return i.modTime }
func (i *fileInfo) IsDir() bool                { return i.mode.IsDir() }
func (i *fileInfo) Type() fs.FileMode          { return i.mode.Type() }
func (i *fileInfo) Info() (fs.FileInfo, error) { return i, nil }
func (i *fileInfo) Sys() any {
	if i.sys == nil {
		return nil
	}
	return i.sys
}

// Remove removes the named file. Use [FileSystem.Rmdir] for a directory.
func (f *FileSystem) Remove(ctx context.Context, name string) error {
	_, err := f.run(ctx, "remove", name, "rm", name)
	return err
}

// RemoveAll removes the named path and anything beneath it. A path that does
// not exist is not an error.
func (f *FileSystem) RemoveAll(ctx context.Context, name string) error {
	_, err := f.run(ctx, "removeall", name, "rm", "-rf", name)
	return err
}

// Rmdir removes an empty directory.
func (f *FileSystem) Rmdir(ctx context.Context, name string) error {
	_, err := f.run(ctx, "rmdir", name, "rmdir", name)
	return err
}

// Rename moves oldpath to newpath.
func (f *FileSystem) Rename(ctx context.Context, oldpath, newpath string) error {
	_, err := f.run(ctx, "rename", oldpath, "mv", oldpath, newpath)
	return err
}

// CopyFile copies src to dst.
func (f *FileSystem) CopyFile(ctx context.Context, src, dst string) error {
	_, err := f.run(ctx, "copyfile", src, "cp", src, dst)
	return err
}

// Exists reports whether the named path exists.
func (f *FileSystem) Exists(ctx context.Context, name string) (bool, error) {
	res, err := f.ec.RunCommand(ctx, RunCommandParams{Cmd: "test", Args: []string{"-e", name}})
	if err != nil {
		return false, err
	}
	return res.ExitCode == 0, nil
}

// Access returns nil if the named path exists, and an error satisfying
// errors.Is(err, fs.ErrNotExist) otherwise.
func (f *FileSystem) Access(ctx context.Context, name string) error {
	ok, err := f.Exists(ctx, name)
	if err != nil {
		return err
	}
	if !ok {
		return pathError("access", name, fs.ErrNotExist)
	}
	return nil
}

// Chmod changes the permission bits of the named file.
func (f *FileSystem) Chmod(ctx context.Context, name string, mode fs.FileMode) error {
	bits := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		bits |= 0o4000
	}
	if mode&fs.ModeSetgid != 0 {
		bits |= 0o2000
	}
	if mode&fs.ModeSticky != 0 {
		bits |= 0o1000
	}
	_, err := f.run(ctx, "chmod", name, "chmod", strconv.FormatUint(uint64(bits), 8), name)
	return err
}

// Chown changes the numeric owner and group of the named file.
func (f *FileSystem) Chown(ctx context.Context, name string, uid, gid int) error {
	_, err := f.run(ctx, "chown", name, "chown", fmt.Sprintf("%d:%d", uid, gid), name)
	return err
}

// Symlink creates newname as a symbolic link to oldname.
func (f *FileSystem) Symlink(ctx context.Context, oldname, newname string) error {
	_, err := f.run(ctx, "symlink", newname, "ln", "-s", oldname, newname)
	return err
}

// Readlink returns the destination of the named symbolic link.
func (f *FileSystem) Readlink(ctx context.Context, name string) (string, error) {
	stdout, err := f.run(ctx, "readlink", name, "readlink", name)
	if err != nil {
		var ce *cmdError
		if errors.As(err, &ce) {
			return "", pathError("readlink", name, fs.ErrInvalid)
		}
		return "", err
	}
	return strings.TrimSuffix(stdout, "\n"), nil
}

// Realpath returns the canonical absolute path, with symbolic links
// resolved.
func (f *FileSystem) Realpath(ctx context.Context, name string) (string, error) {
	stdout, err := f.run(ctx, "realpath", name, "realpath", name)
	return strings.TrimSuffix(stdout, "\n"), err
}

// Truncate changes the size of the named file.
func (f *FileSystem) Truncate(ctx context.Context, name string, size int64) error {
	_, err := f.run(ctx, "truncate", name, "truncate", "-s", strconv.FormatInt(size, 10), name)
	return err
}

// MkdirTemp creates a new directory whose name starts with prefix and
// returns its path. A random suffix is appended.
func (f *FileSystem) MkdirTemp(ctx context.Context, prefix string) (string, error) {
	stdout, err := f.run(ctx, "mkdtemp", prefix, "mktemp", "-d", prefix+"XXXXXX")
	return strings.TrimSpace(stdout), err
}
