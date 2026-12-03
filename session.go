package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ExecutionContext is the set of operations shared by [Sandbox], [Session]
// and [User]: running commands and moving files.
type ExecutionContext interface {
	RunCommand(ctx context.Context, params RunCommandParams) (*CommandFinished, error)
	StartCommand(ctx context.Context, params RunCommandParams) (*Command, error)
	MkDir(ctx context.Context, path string) error
	ReadFile(ctx context.Context, file ReadFileParams) (io.ReadCloser, error)
	ReadFileBytes(ctx context.Context, file ReadFileParams) ([]byte, error)
	WriteFiles(ctx context.Context, files []File) error
}

var (
	_ ExecutionContext = (*Sandbox)(nil)
	_ ExecutionContext = (*Session)(nil)
	_ ExecutionContext = (*User)(nil)
)

// Session is one run of a sandbox's virtual machine. Operations on a Session
// address exactly that run: unlike [Sandbox], it never resumes a stopped
// sandbox. It is safe for concurrent use.
type Session struct {
	c *Client

	mu     sync.RWMutex
	data   wireSession
	routes []Route
}

func newSession(c *Client, data wireSession, routes []Route) *Session {
	return &Session{c: c, data: data, routes: routes}
}

// ID is the session's identifier.
func (s *Session) ID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.ID
}

// Info returns the session's metadata as last reported by the API.
func (s *Session) Info() SessionInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.info()
}

// Routes returns the public URLs of the session's exposed ports.
func (s *Session) Routes() []Route {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]Route(nil), s.routes...)
}

// Domain returns the public URL for an exposed port.
func (s *Session) Domain(port int) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.routes {
		if r.Port == port {
			return "https://" + r.Subdomain + ".vercel.run", nil
		}
	}
	return "", fmt.Errorf("sandbox: no route for port %d", port)
}

func (s *Session) set(data wireSession) {
	s.mu.Lock()
	s.data = data
	s.mu.Unlock()
}

func (s *Session) setRoutes(routes []Route) {
	s.mu.Lock()
	s.routes = routes
	s.mu.Unlock()
}

func (s *Session) path(suffix string) string {
	return "/v2/sandboxes/sessions/" + url.PathEscape(s.ID()) + suffix
}

// RunCommand runs a command and waits for it to exit. A non-zero exit code
// is reported in the result, not as an error.
//
// If writing to params.Stdout or params.Stderr fails, the command still runs
// to completion and both the result and the write error are returned.
func (s *Session) RunCommand(ctx context.Context, params RunCommandParams) (*CommandFinished, error) {
	fin, _, err := s.runCommand(ctx, params)
	return fin, err
}

// runCommand also reports whether the command started, which decides
// whether a failure may be retried against a resumed session.
func (s *Session) runCommand(ctx context.Context, params RunCommandParams) (fin *CommandFinished, started bool, err error) {
	if params.AttachStdin && params.Stdin == nil {
		return nil, false, errors.New("sandbox: AttachStdin requires StartCommand; RunCommand would wait for input that can never be written")
	}
	sessionID := s.ID()
	// The stream runs under its own context so that a failed stdin copy can
	// end it without waiting for the command to exit.
	caller := ctx
	ctx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()
	resp, err := s.c.t.do(ctx, reqSpec{
		method:  http.MethodPost,
		path:    s.path("/cmd"),
		body:    params.body(true),
		noRetry: true,
		stream:  true,
	})
	if err != nil {
		return nil, false, err
	}
	if !isOK(resp) {
		return nil, false, errorFromResponse(resp)
	}
	defer resp.Body.Close()
	if !isNDJSON(resp) {
		e := newAPIError(resp, "Expected a stream of command data", nil)
		e.SessionID = sessionID
		return nil, false, e
	}

	lr := newLineReader(ctx, resp.Body)
	var first wireLogLine
	if err := lr.next(&first); err != nil {
		if errors.Is(err, io.EOF) || isConnError(err) {
			return nil, false, &StreamError{Code: "stream_ended_early", Message: "Stream ended before command data was received", SessionID: sessionID}
		}
		return nil, false, err
	}
	if first.Command == nil {
		return nil, false, fmt.Errorf("sandbox: command stream did not start with command data")
	}
	cmd := newCommand(s.c, sessionID, first.Command)

	var pipe *stdinPipe
	if params.Stdin != nil {
		pipe = startStdinPipe(caller, cmd, params.Stdin, true)
		defer pipe.stop()
		stopWatch := context.AfterFunc(pipe.failed, cancelStream)
		defer stopWatch()
	}
	pipeErr := func() error {
		if pipe == nil {
			return nil
		}
		return pipe.err()
	}
	if params.OnStart != nil {
		params.OnStart(cmd)
	}

	var stdout, stderr strings.Builder
	var d delivered
	var writeErr error
	onLog := func(line LogLine) bool {
		if line.Stream == Stdout {
			stdout.WriteString(line.Data)
		} else {
			stderr.WriteString(line.Data)
		}
		if writeErr == nil {
			writeErr = writeLog(line, params.Stdout, params.Stderr)
		}
		return true
	}

	final, err := readCommandStream(lr, sessionID, &d, onLog)
	if err != nil {
		if perr := pipeErr(); perr != nil {
			return nil, true, perr
		}
		if ctx.Err() != nil {
			return nil, true, ctx.Err()
		}
		if !isConnError(err) {
			return nil, true, err
		}
		// The stream dropped mid-command. Pick the output up from the logs
		// endpoint, then ask for the result.
		if err := s.c.streamLogs(ctx, sessionID, cmd.ID, &d, onLog); err != nil {
			return nil, true, err
		}
		if final, err = s.c.getCommand(ctx, sessionID, cmd.ID, true); err != nil {
			return nil, true, err
		}
	}

	if perr := pipeErr(); perr != nil {
		return nil, true, perr
	}
	// The command was handed out through OnStart, so guard the write.
	cmd.outMu.Lock()
	cmd.output = &commandOutput{stdout: stdout.String(), stderr: stderr.String(), both: stdout.String() + stderr.String()}
	cmd.outMu.Unlock()
	fin = finishedFrom(cmd, final)
	if writeErr != nil {
		return fin, true, fmt.Errorf("sandbox: copy command output: %w", writeErr)
	}
	return fin, true, nil
}

// readCommandStream consumes log records until the finished command arrives.
func readCommandStream(lr *lineReader, sessionID string, d *delivered, onLog func(LogLine) bool) (*wireCommand, error) {
	for {
		var rec wireLogLine
		if err := lr.next(&rec); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, &connError{err: errors.New("stream ended before command finished")}
			}
			return nil, err
		}
		if rec.Command != nil {
			return rec.Command, nil
		}
		line, err := rec.logLine(sessionID)
		if err != nil {
			return nil, err
		}
		*d.of(line.Stream) += len(line.Data)
		onLog(line)
	}
}

// StartCommand starts a command and returns without waiting for it. Use the
// returned [Command] to follow its logs, write to its input, wait for it or
// kill it.
//
// When params.Stdout, Stderr or Stdin are set, they are served by background
// goroutines that end when the command does; call [Command.Wait] to wait for
// them and learn of any copy error, or [Command.Close] to stop them early.
// The context passed here only governs starting the command.
func (s *Session) StartCommand(ctx context.Context, params RunCommandParams) (*Command, error) {
	if params.OnStart != nil {
		return nil, errors.New("sandbox: OnStart is only valid with RunCommand; StartCommand returns the command directly")
	}
	sessionID := s.ID()
	var out wireCommandResponse
	if err := s.c.t.call(ctx, reqSpec{method: http.MethodPost, path: s.path("/cmd"), body: params.body(false)}, &out); err != nil {
		return nil, err
	}
	if out.Command == nil {
		return nil, fmt.Errorf("sandbox: response did not include a command")
	}
	cmd := newCommand(s.c, sessionID, out.Command)
	bg, stop := context.WithCancel(context.WithoutCancel(ctx))
	cmd.stopBackground = stop
	if params.Stdin != nil {
		cmd.pipe = startStdinPipe(bg, cmd, params.Stdin, false)
	}
	if params.Stdout != nil || params.Stderr != nil {
		cmd.pump = startLogPump(bg, cmd, params.Stdout, params.Stderr)
	}
	return cmd, nil
}

// GetCommand returns a handle to a command previously started in this
// session.
func (s *Session) GetCommand(ctx context.Context, cmdID string) (*Command, error) {
	sessionID := s.ID()
	w, err := s.c.getCommand(ctx, sessionID, cmdID, false)
	if err != nil {
		return nil, err
	}
	return newCommand(s.c, sessionID, w), nil
}

// InteractiveSession is the endpoint of an interactive terminal. Connecting
// to it is left to the caller.
type InteractiveSession struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

// OpenInteractive opens an interactive terminal endpoint in the session.
func (s *Session) OpenInteractive(ctx context.Context) (*InteractiveSession, error) {
	var out InteractiveSession
	err := s.c.t.call(ctx, reqSpec{method: http.MethodPost, path: s.path("/interactive"), body: map[string]any{}}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// StopResult is the outcome of stopping a session.
type StopResult struct {
	// Session is the session's final metadata.
	Session SessionInfo
	// Sandbox is the sandbox's metadata after the stop, when the API
	// returned it.
	Sandbox *Info
	// Snapshot is the snapshot taken on stop, for a persistent sandbox.
	Snapshot *SnapshotInfo
}

// Stop stops the session.
func (s *Session) Stop(ctx context.Context) (*StopResult, error) {
	res, _, err := s.stop(ctx)
	return res, err
}

func (s *Session) stop(ctx context.Context) (*StopResult, *wireSandbox, error) {
	var out wireStopResponse
	if err := s.c.t.call(ctx, reqSpec{method: http.MethodPost, path: s.path("/stop")}, &out); err != nil {
		return nil, nil, err
	}
	s.set(out.Session)
	res := &StopResult{Session: out.Session.info()}
	if out.Sandbox != nil {
		res.Sandbox = Ptr(out.Sandbox.info())
	}
	if out.Snapshot != nil {
		res.Snapshot = Ptr(out.Snapshot.info())
	}
	return res, out.Sandbox, nil
}

// UpdateNetworkPolicy replaces the network policy of this session only. The
// sandbox's saved configuration is not changed; use [Sandbox.Update] for
// that.
func (s *Session) UpdateNetworkPolicy(ctx context.Context, policy *NetworkPolicy) error {
	if policy == nil {
		return errors.New("sandbox: network policy is required")
	}
	if err := policy.Validate(); err != nil {
		return err
	}
	var out wireSessionResponse
	if err := s.c.t.call(ctx, reqSpec{method: http.MethodPost, path: s.path("/network-policy"), body: policy}, &out); err != nil {
		return err
	}
	s.set(out.Session)
	return nil
}

// ExtendTimeout adds d to the time the session may keep running.
func (s *Session) ExtendTimeout(ctx context.Context, d time.Duration) error {
	var out wireSessionResponse
	err := s.c.t.call(ctx, reqSpec{
		method: http.MethodPost,
		path:   s.path("/extend-timeout"),
		body:   map[string]any{"duration": d.Milliseconds()},
	}, &out)
	if err != nil {
		return err
	}
	s.set(out.Session)
	return nil
}

// SnapshotParams are options for taking a snapshot.
type SnapshotParams struct {
	// Expiration, when set, is how long the snapshot lives. Zero means it
	// never expires.
	Expiration *time.Duration
}

// Snapshot captures the session's filesystem. Taking a snapshot stops the
// session.
func (s *Session) Snapshot(ctx context.Context, params SnapshotParams) (*Snapshot, error) {
	spec := reqSpec{method: http.MethodPost, path: s.path("/snapshot"), stream: true}
	if params.Expiration != nil {
		spec.body = map[string]any{"expiration": params.Expiration.Milliseconds()}
	}
	var out wireSnapshotResponse
	if err := s.c.t.call(ctx, spec, &out); err != nil {
		return nil, err
	}
	if out.Session != nil {
		s.set(*out.Session)
	}
	return &Snapshot{c: s.c, data: out.Snapshot}, nil
}

// MkDir creates a directory. A relative path is resolved against the
// sandbox's working directory.
func (s *Session) MkDir(ctx context.Context, path string) error {
	return s.c.t.call(ctx, reqSpec{method: http.MethodPost, path: s.path("/fs/mkdir"), body: map[string]any{"path": path}}, nil)
}

// ReadFileParams name a file inside the sandbox.
type ReadFileParams struct {
	// Path of the file. A relative path is resolved against Cwd.
	Path string
	// Cwd defaults to the sandbox's working directory.
	Cwd string
}

// ReadFile opens a file in the sandbox for reading. The caller must close
// the returned reader. A missing file gives an error for which
// errors.Is(err, fs.ErrNotExist) is true.
func (s *Session) ReadFile(ctx context.Context, file ReadFileParams) (io.ReadCloser, error) {
	body := map[string]any{"path": file.Path}
	if file.Cwd != "" {
		body["cwd"] = file.Cwd
	}
	resp, err := s.c.t.do(ctx, reqSpec{method: http.MethodPost, path: s.path("/fs/read"), body: body, stream: true})
	if err != nil {
		return nil, err
	}
	// The endpoint must answer with an octet-stream. Anything else is an
	// error payload that must not be handed back as file content.
	contentType := resp.Header.Get("Content-Type")
	if !isOK(resp) || !strings.Contains(contentType, "application/octet-stream") {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			e := newAPIError(resp, notOKMessage(resp.StatusCode), raw)
			return nil, &fs.PathError{Op: "open", Path: file.Path, Err: e}
		}
		if contentType == "" {
			contentType = "(none)"
		}
		return nil, newAPIError(resp, fmt.Sprintf("Unexpected response reading file: status %d, content-type %s", resp.StatusCode, contentType), raw)
	}
	return resp.Body, nil
}

// ReadFileBytes reads a whole file from the sandbox into memory.
func (s *Session) ReadFileBytes(ctx context.Context, file ReadFileParams) ([]byte, error) {
	return readAllFile(ctx, s, file)
}

func readAllFile(ctx context.Context, ec ExecutionContext, file ReadFileParams) ([]byte, error) {
	rc, err := ec.ReadFile(ctx, file)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("sandbox: read file %s: %w", file.Path, err)
	}
	return data, nil
}

// DownloadFile copies a file from the sandbox to dst on the local disk and
// returns dst as an absolute path.
func (s *Session) DownloadFile(ctx context.Context, src ReadFileParams, dst string, opts DownloadOptions) (string, error) {
	return downloadFile(ctx, s, src, dst, opts)
}

// WriteFiles writes files into the sandbox, creating parent directories as
// needed. Relative paths are resolved against the sandbox's working
// directory.
func (s *Session) WriteFiles(ctx context.Context, files []File) error {
	s.mu.RLock()
	cwd := s.data.Cwd
	s.mu.RUnlock()
	return s.c.writeFiles(ctx, s.ID(), cwd, "/", files)
}
