package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
)

// lineReader reads newline-delimited JSON records from a response body and
// tells a clean end of stream apart from one that was cut off.
type lineReader struct {
	ctx context.Context
	br  *bufio.Reader
}

func newLineReader(ctx context.Context, r io.Reader) *lineReader {
	return &lineReader{ctx: ctx, br: bufio.NewReaderSize(r, 64*1024)}
}

// next decodes the next record into v. It returns io.EOF at a clean end, a
// *connError when the stream was interrupted or ended mid-record, and the
// context's error when the context is done.
func (l *lineReader) next(v any) error {
	for {
		line, err := l.br.ReadBytes('\n')
		if err != nil && l.ctx.Err() != nil {
			return l.ctx.Err()
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			if jerr := json.Unmarshal(trimmed, v); jerr != nil {
				if err != nil {
					return &connError{err: fmt.Errorf("stream ended with an incomplete JSON record: %w", jerr)}
				}
				return fmt.Errorf("sandbox: invalid stream record: %w", jerr)
			}
			return nil
		}
		if err == nil {
			continue
		}
		if errors.Is(err, io.EOF) {
			return io.EOF
		}
		return &connError{err: err}
	}
}

func isNDJSON(resp *http.Response) bool {
	mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return err == nil && mt == "application/x-ndjson"
}

// LogLine is a chunk of a command's output.
type LogLine struct {
	// Stream is [Stdout] or [Stderr].
	Stream OutputStream
	// Data is the text written. Chunks do not necessarily end on line
	// boundaries.
	Data string
}

// OutputStream names a command's output stream.
type OutputStream string

const (
	Stdout OutputStream = "stdout"
	Stderr OutputStream = "stderr"
	// Both selects stdout and stderr together, for [Command.Output].
	Both OutputStream = "both"
)

// logLine converts a stream record into a LogLine. A record on the "error"
// stream becomes a *StreamError.
func (w *wireLogLine) logLine(sessionID string) (LogLine, error) {
	switch w.Stream {
	case "error":
		var data struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		json.Unmarshal(w.Data, &data)
		return LogLine{}, &StreamError{Code: data.Code, Message: data.Message, SessionID: sessionID}
	case "stdout", "stderr":
		var data string
		if err := json.Unmarshal(w.Data, &data); err != nil {
			return LogLine{}, fmt.Errorf("sandbox: invalid log record: %w", err)
		}
		return LogLine{Stream: OutputStream(w.Stream), Data: data}, nil
	}
	return LogLine{}, fmt.Errorf("sandbox: invalid log record: unknown stream %q", w.Stream)
}

// delivered counts the bytes of each stream already handed to the caller, so
// a reconnected log stream can skip them.
type delivered struct{ stdout, stderr int }

func (d *delivered) of(s OutputStream) *int {
	if s == Stdout {
		return &d.stdout
	}
	return &d.stderr
}
