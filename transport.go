package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"strconv"
	"time"
)

const defaultBaseURL = "https://api.vercel.com"

var userAgent = fmt.Sprintf("vercel-sandbox-go/%s (Go/%s; %s/%s)", Version, runtime.Version(), runtime.GOOS, runtime.GOARCH)

// transport sends requests to the Sandbox API with authentication, the team
// query parameter, and retries.
type transport struct {
	baseURL        string
	hc             *http.Client
	tokens         *tokenSource
	authHeaders    func(ctx context.Context, req *http.Request) (http.Header, error)
	requestTimeout time.Duration

	// retryBase is the first backoff delay; sleep waits or returns ctx.Err().
	// Both are fields so tests can run without real delays.
	retryBase time.Duration
	sleep     func(ctx context.Context, d time.Duration) error
}

// reqSpec describes one API request.
type reqSpec struct {
	method  string
	path    string
	query   url.Values
	body    any       // marshalled as JSON when non-nil
	raw     io.Reader // streamed as-is; such a request is never retried
	headers http.Header
	// retries is the number of retries after the first attempt.
	// Zero means the default (2); use noRetry to disable.
	retries int
	noRetry bool
	// stream marks a long-lived response, exempt from the per-attempt timeout.
	stream bool
}

const defaultRetries = 2

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// do sends the request, retrying network errors, 429 and 5xx responses. When
// retries run out on a retryable status, the last response is returned so the
// caller can turn it into an [APIError].
func (t *transport) do(ctx context.Context, spec reqSpec) (*http.Response, error) {
	var payload []byte
	if spec.body != nil {
		var err error
		if payload, err = json.Marshal(spec.body); err != nil {
			return nil, fmt.Errorf("sandbox: encode request: %w", err)
		}
	}
	retries := defaultRetries
	if spec.retries > 0 {
		retries = spec.retries
	}
	if spec.noRetry || spec.raw != nil {
		retries = 0
	}

	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		resp, err := t.attempt(ctx, spec, payload)
		last := attempt >= retries
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if last {
				return nil, err
			}
		} else {
			retryable := resp.StatusCode == http.StatusTooManyRequests || (resp.StatusCode >= 500 && resp.StatusCode < 600)
			if !retryable {
				return resp, nil
			}
			retryAfter := retryAfterSeconds(resp)
			// Don't hold the caller for a long rate-limit window.
			if last || (resp.StatusCode == http.StatusTooManyRequests && retryAfter > 20) {
				return resp, nil
			}
			drain(resp)
			if resp.StatusCode == http.StatusTooManyRequests && retryAfter > 0 {
				if err := t.sleep(ctx, time.Duration(retryAfter*float64(time.Second))); err != nil {
					return nil, err
				}
			}
		}
		if err := t.sleep(ctx, t.backoff(attempt)); err != nil {
			return nil, err
		}
	}
}

// backoff is exponential from retryBase with factor 2, randomised between
// one and two times the computed delay.
func (t *transport) backoff(attempt int) time.Duration {
	d := float64(t.retryBase) * float64(uint(1)<<uint(attempt))
	return time.Duration(d * (1 + rand.Float64()))
}

func retryAfterSeconds(resp *http.Response) float64 {
	v, err := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64)
	if err != nil {
		return 0
	}
	return v
}

func drain(resp *http.Response) {
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
}

func (t *transport) attempt(ctx context.Context, spec reqSpec, payload []byte) (*http.Response, error) {
	cancel := func() {}
	if t.requestTimeout > 0 && !spec.stream && spec.raw == nil {
		ctx, cancel = context.WithTimeout(ctx, t.requestTimeout)
	}

	u, err := url.Parse(t.baseURL + spec.path)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("sandbox: build url: %w", err)
	}
	token, teamID := t.tokens.current()
	q := u.Query()
	q.Set("teamId", teamID)
	for k, vs := range spec.query {
		q.Del(k)
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	u.RawQuery = q.Encode()

	var body io.Reader
	switch {
	case spec.raw != nil:
		body = spec.raw
	case payload != nil:
		body = bytes.NewReader(payload)
	}
	method := spec.method
	if method == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("sandbox: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	for k, vs := range spec.headers {
		req.Header[k] = vs
	}
	if t.authHeaders != nil {
		extra, err := t.authHeaders(ctx, req)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("sandbox: auth headers: %w", err)
		}
		for k, vs := range extra {
			req.Header[k] = vs
		}
	} else if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := t.hc.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// cancelBody releases the per-attempt timeout once the body is closed.
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

var (
	sessionIDPattern   = regexp.MustCompile(`/v2/sandboxes/sessions/([^/?]+)`)
	sandboxNamePattern = regexp.MustCompile(`/v2/sandboxes/([^/?]+)`)
)

// newAPIError builds an APIError for resp, reading the addressed session or
// sandbox out of the request URL.
func newAPIError(resp *http.Response, message string, body []byte) *APIError {
	e := &APIError{StatusCode: resp.StatusCode, Message: message, Body: body, Header: resp.Header}
	if resp.Request != nil && resp.Request.URL != nil {
		p := resp.Request.URL.EscapedPath()
		if m := sessionIDPattern.FindStringSubmatch(p); m != nil {
			e.SessionID = m[1]
		} else if m := sandboxNamePattern.FindStringSubmatch(p); m != nil && m[1] != "sessions" && m[1] != "snapshots" {
			if name, err := url.PathUnescape(m[1]); err == nil {
				e.SandboxName = name
			} else {
				e.SandboxName = m[1]
			}
		}
	}
	var envelope struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil {
		e.Code = envelope.Error.Code
		if resp.StatusCode >= 400 && envelope.Error.Message != "" && message == notOKMessage(resp.StatusCode) {
			e.Message = message + ": " + envelope.Error.Message
		}
	}
	return e
}

func notOKMessage(status int) string {
	return fmt.Sprintf("Status code %d is not ok", status)
}

// errorFromResponse consumes resp and returns the APIError for a non-2xx
// status.
func errorFromResponse(resp *http.Response) error {
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return newAPIError(resp, notOKMessage(resp.StatusCode), body)
}

func isOK(resp *http.Response) bool { return resp.StatusCode >= 200 && resp.StatusCode < 300 }

// decode consumes resp. A non-2xx status or an unparseable body becomes an
// APIError; otherwise the JSON body is decoded into out (which may be nil to
// discard it).
func decode(resp *http.Response, out any) error {
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		if resp.Request != nil && resp.Request.Context().Err() != nil {
			return resp.Request.Context().Err()
		}
		return &bodyReadError{newAPIError(resp, "Can't read response text: "+err.Error(), nil)}
	}
	if !isOK(resp) {
		return newAPIError(resp, notOKMessage(resp.StatusCode), body)
	}
	if out == nil {
		return nil
	}
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte("{}")
	}
	if err := json.Unmarshal(body, out); err != nil {
		return newAPIError(resp, "Can't parse JSON: "+err.Error(), body)
	}
	return nil
}

// call sends spec and decodes the JSON response into out.
func (t *transport) call(ctx context.Context, spec reqSpec, out any) error {
	resp, err := t.do(ctx, spec)
	if err != nil {
		return err
	}
	return decode(resp, out)
}
