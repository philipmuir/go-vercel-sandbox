package sandbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Signal is a Linux signal number, for [Command.Kill].
type Signal int

const (
	SIGHUP  Signal = 1
	SIGINT  Signal = 2
	SIGQUIT Signal = 3
	SIGKILL Signal = 9
	SIGTERM Signal = 15
	SIGCONT Signal = 18
	SIGSTOP Signal = 19
)

// RunCommandParams describe a command to run in a sandbox.
type RunCommandParams struct {
	// Cmd is the program to run.
	Cmd string
	// Args are its arguments. No shell is involved; run "sh" with "-c" for
	// shell syntax.
	Args []string
	// Cwd is the working directory. Defaults to the sandbox's.
	Cwd string
	// Env adds environment variables for this command.
	Env map[string]string
	// Sudo runs the command as root.
	Sudo bool
	// Stdout and Stderr, when set, receive the command's output as it
	// arrives.
	Stdout io.Writer
	Stderr io.Writer
	// Stdin, when set, is copied to the command's standard input, which is
	// closed once the reader is exhausted. If Stdin is a reader whose Read
	// can block forever, the copying goroutine can outlive the command.
	Stdin io.Reader
	// AttachStdin keeps standard input open for [Command.WriteStdin]. It is
	// only valid with StartCommand: a command run to completion would wait
	// for input that can never be written.
	AttachStdin bool
	// Timeout stops the command after this long, when positive.
	Timeout time.Duration
	// OnStart, for RunCommand only, is called once the command has started
	// and before any output is delivered. It is the way to learn the ID of a
	// command that RunCommand is still waiting on.
	OnStart func(*Command)
}

func (p *RunCommandParams) body(wait bool) map[string]any {
	args := p.Args
	if args == nil {
		args = []string{}
	}
	env := p.Env
	if env == nil {
		env = map[string]string{}
	}
	body := map[string]any{"command": p.Cmd, "args": args, "env": env, "sudo": p.Sudo}
	if p.Cwd != "" {
		body["cwd"] = p.Cwd
	}
	if p.Stdin != nil || p.AttachStdin {
		body["attachStdin"] = true
	}
	if p.Timeout > 0 {
		body["timeout"] = p.Timeout.Milliseconds()
	}
	if wait {
		body["wait"] = true
		body["logs"] = true
	}
	return body
}

// Command is a command started in a sandbox. It is safe for concurrent use.
type Command struct {
	// ID identifies the command within its session.
	ID string
	// Name is the program that was run, and Args its arguments.
	Name string
	Args []string
	// Cwd is the directory the command runs in.
	Cwd string
	// SessionID is the session the command runs in.
	SessionID string
	// StartedAt is when the command started.
	StartedAt time.Time

	c *Client

	outMu  sync.Mutex
	output *commandOutput

	stdinTurn   chan struct{} // one-slot semaphore serialising stdin writes
	stdinMu     sync.Mutex
	stdinOffset *int64
	stdinErr    error

	outTurn chan struct{} // one-slot semaphore: one log read for Output at a time

	bgMu           sync.Mutex
	pipe           *stdinPipe
	pump           *logPump
	stopBackground context.CancelFunc
}

type commandOutput struct{ stdout, stderr, both string }

// CommandFinished is a command that has exited.
type CommandFinished struct {
	*Command
	// ExitCode is the command's exit status. A non-zero status is not
	// reported as an error.
	ExitCode int
	// Duration is how long the command ran, when the API reports it.
	Duration time.Duration
}

func newCommand(c *Client, sessionID string, w *wireCommand) *Command {
	return &Command{
		ID:        w.ID,
		Name:      w.Name,
		Args:      w.Args,
		Cwd:       w.Cwd,
		SessionID: sessionID,
		StartedAt: w.StartedAt.Time,
		c:         c,
		stdinTurn: make(chan struct{}, 1),
		outTurn:   make(chan struct{}, 1),
	}
}

func finishedFrom(cmd *Command, w *wireCommand) *CommandFinished {
	fin := &CommandFinished{Command: cmd, Duration: time.Duration(w.DurationMs)}
	if w.ExitCode != nil {
		fin.ExitCode = *w.ExitCode
	}
	return fin
}

func (c *Command) path(suffix string) string {
	return "/v2/sandboxes/sessions/" + url.PathEscape(c.SessionID) + "/cmd/" + url.PathEscape(c.ID) + suffix
}

func (c *Client) getCommand(ctx context.Context, sessionID, cmdID string, wait bool) (*wireCommand, error) {
	spec := reqSpec{path: "/v2/sandboxes/sessions/" + url.PathEscape(sessionID) + "/cmd/" + url.PathEscape(cmdID)}
	if wait {
		spec.query = url.Values{"wait": {"true"}}
		spec.stream = true
	}
	// A long wait can lose its connection after the headers arrive. The
	// request is a read, so ask again.
	for attempt := 0; ; attempt++ {
		var out wireCommandResponse
		err := c.t.call(ctx, spec, &out)
		var cut *bodyReadError
		if errors.As(err, &cut) && attempt < defaultRetries && ctx.Err() == nil {
			if serr := c.t.sleep(ctx, c.t.backoff(attempt)); serr != nil {
				return nil, serr
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		if out.Command == nil {
			return nil, fmt.Errorf("sandbox: response did not include a command")
		}
		return out.Command, nil
	}
}

// Close stops the background copying of output and input that StartCommand
// set up for Stdout, Stderr and Stdin. It does not stop the command; use
// [Command.Kill] for that. Close is safe to call more than once, and is not
// needed once Wait has returned.
func (c *Command) Close() error {
	c.bgMu.Lock()
	stop := c.stopBackground
	c.bgMu.Unlock()
	if stop != nil {
		stop()
	}
	return nil
}

// Logs streams the command's output from the beginning. The stream ends when
// the command exits. Breaking out of the loop closes the connection; a
// dropped connection is retried without repeating output already yielded.
//
// A failure is yielded as the final element, with a zero LogLine. The API
// reporting an error inside the stream yields a *[StreamError].
func (c *Command) Logs(ctx context.Context) iter.Seq2[LogLine, error] {
	return func(yield func(LogLine, error) bool) {
		stopped := false
		err := c.c.streamLogs(ctx, c.SessionID, c.ID, &delivered{}, func(line LogLine) bool {
			if !yield(line, nil) {
				stopped = true
				return false
			}
			return true
		})
		if err != nil && !stopped {
			yield(LogLine{}, err)
		}
	}
}

// streamLogs reads a command's log stream, calling fn for each chunk until it
// returns false. Bytes counted in d are skipped, and d is advanced as chunks
// are delivered, so the same d can be carried across reconnects.
func (c *Client) streamLogs(ctx context.Context, sessionID, cmdID string, d *delivered, fn func(LogLine) bool) error {
	path := "/v2/sandboxes/sessions/" + url.PathEscape(sessionID) + "/cmd/" + url.PathEscape(cmdID) + "/logs"
	for attempt := 0; ; attempt++ {
		done, err := c.streamLogsOnce(ctx, path, sessionID, d, fn)
		if done || err == nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isConnError(err) || attempt >= 2 {
			return err
		}
		if err := c.t.sleep(ctx, c.t.retryBase/2*time.Duration(1<<attempt)); err != nil {
			return err
		}
	}
}

// streamLogsOnce reports done when fn asked to stop.
func (c *Client) streamLogsOnce(ctx context.Context, path, sessionID string, d *delivered, fn func(LogLine) bool) (done bool, err error) {
	resp, err := c.t.do(ctx, reqSpec{path: path, stream: true})
	if err != nil {
		return false, err
	}
	if !isOK(resp) {
		return false, errorFromResponse(resp)
	}
	defer resp.Body.Close()
	if !isNDJSON(resp) {
		e := newAPIError(resp, "Expected a stream of logs", nil)
		e.SessionID = sessionID
		return false, e
	}

	skip := *d
	lr := newLineReader(ctx, resp.Body)
	for {
		var rec wireLogLine
		if err := lr.next(&rec); err != nil {
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			return false, err
		}
		line, err := rec.logLine(sessionID)
		if err != nil {
			return false, err
		}
		// A reconnected stream replays from the start: drop what the caller
		// already has.
		original := len(line.Data)
		if n := min(*skip.of(line.Stream), original); n > 0 {
			*skip.of(line.Stream) -= n
			line.Data = line.Data[n:]
		}
		if len(line.Data) > 0 || original == 0 {
			*d.of(line.Stream) += len(line.Data)
			if !fn(line) {
				return true, nil
			}
		}
	}
}

// Wait blocks until the command exits.
func (c *Command) Wait(ctx context.Context) (*CommandFinished, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.bgMu.Lock()
	pipe, pump := c.pipe, c.pump
	c.bgMu.Unlock()

	// A failed stdin copy ends the wait: the command would otherwise block
	// on input that will never arrive.
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if pipe != nil {
		stop := context.AfterFunc(pipe.failed, cancel)
		defer stop()
	}

	w, err := c.c.getCommand(wctx, c.SessionID, c.ID, true)
	if pipe != nil {
		if perr := pipe.err(); perr != nil {
			// Report the failure once; a later Wait returns the result.
			c.bgMu.Lock()
			if c.pipe == pipe {
				c.pipe = nil
			}
			c.bgMu.Unlock()
			return nil, perr
		}
		if err == nil || ctx.Err() == nil {
			pipe.stop()
		}
	}
	if err != nil {
		return nil, err
	}
	if pump != nil {
		if perr := pump.wait(ctx); perr != nil {
			return finishedFrom(c, w), fmt.Errorf("sandbox: copy command output: %w", perr)
		}
	}
	return finishedFrom(c, w), nil
}

// Output returns everything the command wrote to the given stream, waiting
// for it to exit. The result is cached; a failed read is not.
//
// For a command run with RunCommand, [Both] is stdout followed by stderr,
// which loses the order in which the two were interleaved.
func (c *Command) Output(ctx context.Context, stream OutputStream) (string, error) {
	out := c.cachedOutput()
	if out == nil {
		// One reader at a time; others wait their turn or their context.
		select {
		case c.outTurn <- struct{}{}:
			defer func() { <-c.outTurn }()
		case <-ctx.Done():
			return "", ctx.Err()
		}
		out = c.cachedOutput()
	}
	if out == nil {
		var stdout, stderr, both strings.Builder
		err := c.c.streamLogs(ctx, c.SessionID, c.ID, &delivered{}, func(line LogLine) bool {
			both.WriteString(line.Data)
			if line.Stream == Stdout {
				stdout.WriteString(line.Data)
			} else {
				stderr.WriteString(line.Data)
			}
			return true
		})
		if err != nil {
			return "", err
		}
		out = &commandOutput{stdout: stdout.String(), stderr: stderr.String(), both: both.String()}
		c.outMu.Lock()
		c.output = out
		c.outMu.Unlock()
	}
	switch stream {
	case Stdout:
		return out.stdout, nil
	case Stderr:
		return out.stderr, nil
	case Both, "":
		return out.both, nil
	}
	return "", fmt.Errorf("sandbox: unknown output stream %q", stream)
}

func (c *Command) cachedOutput() *commandOutput {
	c.outMu.Lock()
	defer c.outMu.Unlock()
	return c.output
}

// Stdout returns everything the command wrote to standard output.
func (c *Command) Stdout(ctx context.Context) (string, error) { return c.Output(ctx, Stdout) }

// Stderr returns everything the command wrote to standard error.
func (c *Command) Stderr(ctx context.Context) (string, error) { return c.Output(ctx, Stderr) }

// Kill sends a signal to the command. A zero signal means [SIGTERM].
func (c *Command) Kill(ctx context.Context, sig Signal) error {
	if sig == 0 {
		sig = SIGTERM
	}
	return c.c.t.call(ctx, reqSpec{
		method: http.MethodPost,
		path:   c.path("/kill"),
		body:   map[string]any{"signal": int(sig)},
	}, nil)
}

// stdinChunkBytes is the most data sent in one stdin request.
const stdinChunkBytes = 512 * 1024

// WriteStdin writes data to the command's standard input. The command must
// have been started with Stdin or AttachStdin. Writes from several
// goroutines are applied one at a time, in the order they acquire the turn.
//
// If a write fails after some of its bytes may have been delivered, standard
// input is left in an unknown state and later writes fail; close it or kill
// the command.
func (c *Command) WriteStdin(ctx context.Context, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	release, err := c.acquireStdin(ctx)
	if err != nil {
		return err
	}
	defer release()

	c.stdinMu.Lock()
	prior := c.stdinErr
	c.stdinMu.Unlock()
	if prior != nil {
		return fmt.Errorf("sandbox: stdin is in an unknown state after an earlier write failed; close stdin or kill the command: %w", prior)
	}
	offset, err := c.resolveStdinOffset(ctx)
	if err != nil {
		return err
	}
	sent := 0
	for i := 0; i < len(data); i += stdinChunkBytes {
		chunk := data[i:min(i+stdinChunkBytes, len(data))]
		written, maybeApplied, err := c.c.writeCommandStdin(ctx, c.SessionID, c.ID, chunk, &offset, false)
		if err != nil {
			status, _, isAPI := apiErrorStatus(err)
			rejectedBeforeWrite := isAPI && status >= 400 && status < 500 && !maybeApplied
			c.stdinMu.Lock()
			if sent > 0 || !rejectedBeforeWrite {
				c.stdinErr = err
				c.stdinOffset = nil
			}
			c.stdinMu.Unlock()
			return err
		}
		if written != nil {
			offset = *written
		} else {
			offset += int64(len(chunk))
		}
		c.stdinMu.Lock()
		c.stdinOffset = &offset
		c.stdinMu.Unlock()
		sent++
	}
	return nil
}

// CloseStdin closes the command's standard input, so the command sees end of
// file.
func (c *Command) CloseStdin(ctx context.Context) error {
	release, err := c.acquireStdin(ctx)
	if err != nil {
		return err
	}
	defer release()
	offset, err := c.resolveStdinOffset(ctx)
	if err != nil {
		return err
	}
	_, _, err = c.c.writeCommandStdin(ctx, c.SessionID, c.ID, nil, &offset, true)
	return err
}

func (c *Command) acquireStdin(ctx context.Context) (release func(), err error) {
	select {
	case c.stdinTurn <- struct{}{}:
		return func() { <-c.stdinTurn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// resolveStdinOffset returns how many bytes the server has accepted so far,
// asking it when this handle does not know.
func (c *Command) resolveStdinOffset(ctx context.Context) (int64, error) {
	c.stdinMu.Lock()
	known := c.stdinOffset
	c.stdinMu.Unlock()
	if known != nil {
		return *known, nil
	}
	written, _, err := c.c.writeCommandStdin(ctx, c.SessionID, c.ID, nil, nil, false)
	if err != nil {
		return 0, err
	}
	if written == nil {
		return 0, errors.New("sandbox: the API did not report the bytes written to stdin")
	}
	c.stdinMu.Lock()
	c.stdinOffset = written
	c.stdinMu.Unlock()
	return *written, nil
}

const (
	stdinMaxRetries         = 5
	stdinMaxStalledTimeouts = 2
)

// writeCommandStdin sends one stdin request. With an offset the request is
// safe to resend (the server skips bytes it already has), so it is retried
// across connection failures. Without one, only rate-limited requests are
// retried, since any other failure may already have written the bytes.
//
// maybeApplied reports that an earlier attempt of this request may have
// reached the server before the returned error.
func (c *Client) writeCommandStdin(ctx context.Context, sessionID, cmdID string, data []byte, offset *int64, closeStdin bool) (bytesWritten *int64, maybeApplied bool, err error) {
	body := map[string]any{}
	if len(data) > 0 {
		body["data"] = base64.StdEncoding.EncodeToString(data)
	}
	if offset != nil {
		body["offset"] = *offset
	}
	if closeStdin {
		body["close"] = true
	}
	spec := reqSpec{
		method:  http.MethodPost,
		path:    "/v2/sandboxes/sessions/" + url.PathEscape(sessionID) + "/cmd/" + url.PathEscape(cmdID) + "/stdin",
		body:    body,
		noRetry: true,
	}
	resendable := offset != nil || (len(data) == 0 && !closeStdin)
	backoff := func(attempt int) time.Duration { return c.t.retryBase * time.Duration(1<<attempt) }

	stalled := 0
	var lastWritten int64
	if offset != nil {
		lastWritten = *offset
	}
	parse := func(resp *http.Response) (*int64, bool, error) {
		var out wireCommandResponse
		if err := decode(resp, &out); err != nil {
			return nil, maybeApplied, err
		}
		return out.BytesWritten, maybeApplied, nil
	}

	for attempt := 0; ; attempt++ {
		canRetry := attempt < stdinMaxRetries
		resp, err := c.t.do(ctx, spec)
		if err != nil {
			if !resendable || !canRetry || ctx.Err() != nil {
				return nil, maybeApplied, err
			}
			maybeApplied = true
			if err := c.t.sleep(ctx, backoff(attempt)); err != nil {
				return nil, maybeApplied, err
			}
			continue
		}

		status := resp.StatusCode
		switch {
		case status == http.StatusNotFound && maybeApplied && closeStdin && len(data) == 0:
			// The process exited after applying a close whose response was lost.
			drain(resp)
			return nil, maybeApplied, nil

		case status == http.StatusTooManyRequests && canRetry && retryAfterSeconds(resp) <= 20:
			wait := backoff(attempt)
			if ra := retryAfterSeconds(resp); ra > 0 {
				wait = time.Duration(ra * float64(time.Second))
			}
			drain(resp)
			if err := c.t.sleep(ctx, wait); err != nil {
				return nil, maybeApplied, err
			}
			continue

		case resendable && canRetry && (status == http.StatusBadGateway || status == http.StatusServiceUnavailable):
			maybeApplied = true
			drain(resp)
			if err := c.t.sleep(ctx, backoff(attempt)); err != nil {
				return nil, maybeApplied, err
			}
			continue

		case resendable && canRetry && status == http.StatusGatewayTimeout:
			// The write timed out server-side. Keep going while it reports
			// progress; give up once it stalls.
			maybeApplied = true
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			var timeout struct {
				Error struct {
					BytesWritten *int64 `json:"bytesWritten"`
				} `json:"error"`
			}
			json.Unmarshal(raw, &timeout)
			if w := timeout.Error.BytesWritten; w != nil && *w > lastWritten {
				lastWritten = *w
				stalled = 0
				continue
			}
			stalled++
			if stalled >= stdinMaxStalledTimeouts {
				return nil, maybeApplied, newAPIError(resp, notOKMessage(status), raw)
			}
			continue
		}
		return parse(resp)
	}
}

// stdinPipe copies a reader to a command's standard input in the background.
type stdinPipe struct {
	cancel context.CancelFunc
	// failed is cancelled when the copy fails for a reason other than the
	// command no longer accepting input.
	failed context.Context
	fail   context.CancelFunc

	mu      sync.Mutex
	failure error
}

func (p *stdinPipe) err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failure
}

func (p *stdinPipe) stop() { p.cancel() }

// startStdinPipe begins copying r to cmd's stdin. The copy stops when ctx is
// done or stop is called. With killOnError the command is killed if the copy
// fails, so a caller waiting on it is not left hanging.
func startStdinPipe(ctx context.Context, cmd *Command, r io.Reader, killOnError bool) *stdinPipe {
	ctx, cancel := context.WithCancel(ctx)
	failed, fail := context.WithCancel(context.Background())
	p := &stdinPipe{cancel: cancel, failed: failed, fail: fail}

	go func() {
		defer cancel()
		err := copyStdin(ctx, cmd, r)
		if err == nil || ctx.Err() != nil || inputNoLongerAccepted(err) {
			return
		}
		p.mu.Lock()
		p.failure = err
		p.mu.Unlock()
		if killOnError {
			kctx, kcancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			cmd.Kill(kctx, SIGTERM)
			kcancel()
		}
		fail()
	}()
	return p
}

func copyStdin(ctx context.Context, cmd *Command, r io.Reader) error {
	buf := make([]byte, 64*1024)
	for {
		n, rerr := r.Read(buf)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if n > 0 {
			if err := cmd.WriteStdin(ctx, buf[:n]); err != nil {
				return err
			}
		}
		if rerr == io.EOF {
			return cmd.CloseStdin(ctx)
		}
		if rerr != nil {
			// Let the command see end of input before reporting the failure.
			cmd.CloseStdin(ctx)
			return fmt.Errorf("sandbox: read stdin: %w", rerr)
		}
	}
}

// inputNoLongerAccepted reports the errors that mean the command has exited
// or closed its input, which is not a failure of the copy.
func inputNoLongerAccepted(err error) bool {
	status, code, ok := apiErrorStatus(err)
	return ok && (status == http.StatusNotFound || (status == http.StatusBadRequest && code == "command_stdin_unavailable"))
}

// logPump copies a started command's logs to writers in the background.
type logPump struct {
	done   context.Context
	finish context.CancelFunc
	mu     sync.Mutex
	err    error
}

func startLogPump(ctx context.Context, cmd *Command, stdout, stderr io.Writer) *logPump {
	done, finish := context.WithCancel(context.Background())
	p := &logPump{done: done, finish: finish}
	go func() {
		defer finish()
		var werr error
		err := cmd.c.streamLogs(ctx, cmd.SessionID, cmd.ID, &delivered{}, func(line LogLine) bool {
			werr = writeLog(line, stdout, stderr)
			return werr == nil
		})
		if err == nil {
			err = werr
		}
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
	}()
	return p
}

// wait blocks until the pump has drained the log stream.
func (p *logPump) wait(ctx context.Context) error {
	select {
	case <-p.done.Done():
	case <-ctx.Done():
		return ctx.Err()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func writeLog(line LogLine, stdout, stderr io.Writer) error {
	w := stdout
	if line.Stream == Stderr {
		w = stderr
	}
	if w == nil {
		return nil
	}
	_, err := io.WriteString(w, line.Data)
	return err
}
