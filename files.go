package sandbox

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// File is a file to write into a sandbox.
type File struct {
	// Path inside the sandbox. A relative path is resolved against the
	// sandbox's working directory.
	Path string
	// Content is the file's bytes. Ignored when Reader is set.
	Content []byte
	// Reader, when set, supplies the content instead of Content. Set Size to
	// the number of bytes it will yield so it can be streamed; with Size
	// zero the reader is first read fully into memory.
	Reader io.Reader
	Size   int64
	// Mode holds the permission bits, such as 0o755 for an executable.
	// Zero means 0o644.
	Mode fs.FileMode
}

// DownloadOptions are options for DownloadFile.
type DownloadOptions struct {
	// MkdirAll creates the destination's parent directories.
	MkdirAll bool
}

// normalizePath resolves filePath against cwd and returns it relative to
// extractDir, for use as a tar entry name. Both cwd and extractDir must be
// absolute. All paths are POSIX paths inside the sandbox.
func normalizePath(filePath, cwd, extractDir string) (string, error) {
	if !path.IsAbs(cwd) {
		return "", errors.New("sandbox: cwd dir must be absolute")
	}
	if !path.IsAbs(extractDir) {
		return "", errors.New("sandbox: extractDir must be absolute")
	}
	base := path.Clean(filePath)
	if !path.IsAbs(filePath) {
		base = path.Join(cwd, filePath)
	}
	return posixRel(path.Clean(extractDir), base), nil
}

// posixRel returns target relative to base; both are clean absolute paths.
func posixRel(base, target string) string {
	if base == target {
		return ""
	}
	b := strings.Split(strings.Trim(base, "/"), "/")
	t := strings.Split(strings.Trim(target, "/"), "/")
	if base == "/" {
		b = nil
	}
	if target == "/" {
		t = nil
	}
	i := 0
	for i < len(b) && i < len(t) && b[i] == t[i] {
		i++
	}
	parts := make([]string, 0, len(b)-i+len(t)-i)
	for range b[i:] {
		parts = append(parts, "..")
	}
	parts = append(parts, t[i:]...)
	return strings.Join(parts, "/")
}

// writeFiles uploads files as a gzipped tar, streamed as it is built.
func (c *Client) writeFiles(ctx context.Context, sessionID, cwd, extractDir string, files []File) error {
	// Resolve names first, so a bad path fails before anything is sent.
	names := make([]string, len(files))
	for i, f := range files {
		name, err := normalizePath(f.Path, cwd, extractDir)
		if err != nil {
			return err
		}
		if name == "" {
			return fmt.Errorf("sandbox: invalid file path %q", f.Path)
		}
		names[i] = name
	}

	pr, pw := io.Pipe()
	packed := make(chan error, 1)
	go func() {
		err := packFiles(pw, names, files)
		pw.CloseWithError(err)
		packed <- err
	}()

	// The HTTP client waits for its body reader before returning, and the
	// reader waits on the packer. If the packer is stuck in a File.Reader,
	// only closing the pipe lets a cancelled request return.
	stopWatch := context.AfterFunc(ctx, func() { pr.CloseWithError(ctx.Err()) })
	defer stopWatch()

	resp, err := c.t.do(ctx, reqSpec{
		method: http.MethodPost,
		path:   "/v2/sandboxes/sessions/" + url.PathEscape(sessionID) + "/fs/write",
		raw:    pr,
		headers: http.Header{
			"Content-Type": {"application/gzip"},
			"X-Cwd":        {extractDir},
		},
	})
	// Unblock the packer if the request ended before reading everything.
	pr.CloseWithError(errors.New("sandbox: upload ended"))
	var packErr error
	select {
	case packErr = <-packed:
	case <-ctx.Done():
		// A File.Reader stuck in Read cannot be interrupted; don't wait for it.
		if resp != nil {
			resp.Body.Close()
		}
		return ctx.Err()
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if packErr != nil && !errors.Is(packErr, io.ErrClosedPipe) && packErr.Error() != "sandbox: upload ended" {
			return packErr
		}
		return err
	}
	return decode(resp, nil)
}

func packFiles(w io.Writer, names []string, files []File) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	now := time.Now()
	for i, f := range files {
		var content io.Reader = bytes.NewReader(f.Content)
		size := int64(len(f.Content))
		if f.Reader != nil {
			content, size = f.Reader, f.Size
			if size == 0 {
				buf, err := io.ReadAll(f.Reader)
				if err != nil {
					return fmt.Errorf("sandbox: read content of %s: %w", f.Path, err)
				}
				content, size = bytes.NewReader(buf), int64(len(buf))
			}
		}
		mode := f.Mode.Perm()
		if mode == 0 {
			mode = 0o644
		}
		hdr := &tar.Header{Typeflag: tar.TypeReg, Name: names[i], Size: size, Mode: int64(mode), ModTime: now}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if n, err := io.CopyN(tw, content, size); err != nil {
			if errors.Is(err, io.EOF) {
				return fmt.Errorf("sandbox: content of %s is %d bytes, shorter than its declared size %d", f.Path, n, size)
			}
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func downloadFile(ctx context.Context, ec ExecutionContext, src ReadFileParams, dst string, opts DownloadOptions) (string, error) {
	if src.Path == "" {
		return "", errors.New("sandbox: download: source path is required")
	}
	if dst == "" {
		return "", errors.New("sandbox: download: destination path is required")
	}
	dstPath, err := filepath.Abs(dst)
	if err != nil {
		return "", err
	}
	rc, err := ec.ReadFile(ctx, src)
	if err != nil {
		return "", err
	}
	defer rc.Close()

	if opts.MkdirAll {
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return "", err
		}
	}
	out, err := os.Create(dstPath)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, rc)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dstPath)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("sandbox: download %s: %w", src.Path, err)
	}
	return dstPath, nil
}
