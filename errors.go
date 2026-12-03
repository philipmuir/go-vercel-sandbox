package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
)

// ErrNoCredentials is returned when no credentials were given and none could
// be found in the environment.
var ErrNoCredentials = errors.New("sandbox: no credentials found")

// ErrUserAlreadyExists is returned by [Sandbox.CreateUser] when the username
// is already taken inside the sandbox.
var ErrUserAlreadyExists = errors.New("sandbox: user already exists")

// APIError is returned when the Sandbox API answers with a response the SDK
// cannot use: a non-2xx status, or a body that is not what was expected.
type APIError struct {
	// StatusCode is the HTTP status code of the response.
	StatusCode int
	// Message describes the failure, including the server's own message when
	// the response body carried one.
	Message string
	// Code is the machine-readable error code from the response body, such as
	// "sandbox_stopping", when present.
	Code string
	// Body is the raw response body.
	Body []byte
	// SandboxName is the sandbox the request addressed, when it addressed one.
	SandboxName string
	// SessionID is the session the request addressed, when it addressed one.
	SessionID string
	// Header holds the response headers.
	Header http.Header
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return "sandbox: " + e.Message
	}
	return fmt.Sprintf("sandbox: status code %d", e.StatusCode)
}

// Is reports a 404 as [fs.ErrNotExist], so callers can write
// errors.Is(err, fs.ErrNotExist) for a missing sandbox, snapshot or file.
func (e *APIError) Is(target error) bool {
	return target == fs.ErrNotExist && e.StatusCode == http.StatusNotFound
}

// StreamError is returned when the API reports an error inside a command or
// log stream. This typically happens when the sandbox stops mid-stream.
type StreamError struct {
	Code      string
	Message   string
	SessionID string
}

func (e *StreamError) Error() string {
	return fmt.Sprintf("sandbox: stream error %s: %s", e.Code, e.Message)
}

// connError marks a stream that was cut off before it completed. It is the
// signal to reconnect or fall back to polling; it never reaches callers
// unwrapped when recovery succeeds.
type connError struct{ err error }

func (e *connError) Error() string { return "sandbox: stream interrupted: " + e.err.Error() }
func (e *connError) Unwrap() error { return e.err }

// bodyReadError is an APIError for a response whose body could not be read
// to the end. Callers see the *APIError; idempotent requests may retry.
type bodyReadError struct{ *APIError }

func (e *bodyReadError) Unwrap() error { return e.APIError }

func isConnError(err error) bool {
	var ce *connError
	return errors.As(err, &ce)
}

func apiErrorStatus(err error) (int, string, bool) {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.StatusCode, ae.Code, true
	}
	return 0, "", false
}
