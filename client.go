package sandbox

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// ClientOptions configure a [Client]. The zero value reads credentials from
// the environment and talks to the production API.
type ClientOptions struct {
	// Credentials to use. When nil, they are read from the environment:
	// VERCEL_OIDC_TOKEN first, then VERCEL_TOKEN with VERCEL_ORG_ID (or
	// VERCEL_TEAM_ID) and VERCEL_PROJECT_ID.
	Credentials *Credentials
	// BaseURL of the Vercel API. Defaults to https://api.vercel.com.
	BaseURL string
	// HTTPClient sends the requests. Defaults to a client with no overall
	// timeout, because log streams are long-lived. Wrap its Transport to log
	// or trace requests; every retry is a separate round trip.
	HTTPClient *http.Client
	// AuthHeaders, when set, returns the headers that authenticate each
	// request (retries included), in place of "Authorization: Bearer <token>".
	// Credentials.Token is then optional.
	AuthHeaders func(ctx context.Context, req *http.Request) (http.Header, error)
	// RequestTimeout bounds each attempt of an ordinary request. It does not
	// apply to command streams, log streams or file uploads. Zero means no
	// per-attempt limit; use the context to bound a whole operation.
	RequestTimeout time.Duration
}

// Client talks to the Sandbox API on behalf of one team and project. It is
// safe for concurrent use.
type Client struct {
	t         *transport
	projectID string
}

// NewClient returns a client. It resolves credentials but performs no
// network I/O.
func NewClient(opts ClientOptions) (*Client, error) {
	creds, err := resolveCredentials(opts.Credentials, opts.AuthHeaders != nil, os.Getenv)
	if err != nil {
		return nil, err
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}
	baseURL := strings.TrimRight(opts.BaseURL, "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Client{
		projectID: creds.ProjectID,
		t: &transport{
			baseURL:        baseURL,
			hc:             hc,
			tokens:         newTokenSource(creds, opts.AuthHeaders == nil, os.Getenv),
			authHeaders:    opts.AuthHeaders,
			requestTimeout: opts.RequestTimeout,
			retryBase:      400 * time.Millisecond,
			sleep:          sleepCtx,
		},
	}, nil
}

// ProjectID is the project this client's sandboxes belong to.
func (c *Client) ProjectID() string { return c.projectID }

var (
	defaultMu     sync.Mutex
	defaultClient *Client
)

// DefaultClient returns the client used by the package-level functions. It
// is built from the environment on first use; a failure is not cached, so a
// later call sees credentials added in the meantime.
func DefaultClient() (*Client, error) {
	defaultMu.Lock()
	defer defaultMu.Unlock()
	if defaultClient != nil {
		return defaultClient, nil
	}
	c, err := NewClient(ClientOptions{})
	if err != nil {
		return nil, err
	}
	defaultClient = c
	return c, nil
}

// SetDefaultClient replaces the client used by the package-level functions.
// Passing nil makes the next call rebuild it from the environment.
func SetDefaultClient(c *Client) {
	defaultMu.Lock()
	defer defaultMu.Unlock()
	defaultClient = c
}

// Create creates a sandbox using the default client. See [Client.Create].
func Create(ctx context.Context, params CreateParams) (*Sandbox, error) {
	c, err := DefaultClient()
	if err != nil {
		return nil, err
	}
	return c.Create(ctx, params)
}

// Get fetches a sandbox by name using the default client. See [Client.Get].
func Get(ctx context.Context, params GetParams) (*Sandbox, error) {
	c, err := DefaultClient()
	if err != nil {
		return nil, err
	}
	return c.Get(ctx, params)
}

// GetOrCreate uses the default client. See [Client.GetOrCreate].
func GetOrCreate(ctx context.Context, params GetOrCreateParams) (*Sandbox, error) {
	c, err := DefaultClient()
	if err != nil {
		return nil, err
	}
	return c.GetOrCreate(ctx, params)
}

// Fork forks a sandbox using the default client. See [Client.Fork].
func Fork(ctx context.Context, params ForkParams) (*Sandbox, error) {
	c, err := DefaultClient()
	if err != nil {
		return nil, err
	}
	return c.Fork(ctx, params)
}

// List lists sandboxes using the default client. See [Client.List].
func List(ctx context.Context, params ListParams) (*Page[Info], error) {
	c, err := DefaultClient()
	if err != nil {
		return nil, err
	}
	return c.List(ctx, params)
}

// GetSnapshot fetches a snapshot using the default client.
func GetSnapshot(ctx context.Context, snapshotID string) (*Snapshot, error) {
	c, err := DefaultClient()
	if err != nil {
		return nil, err
	}
	return c.GetSnapshot(ctx, snapshotID)
}

// ListSnapshots lists snapshots using the default client.
func ListSnapshots(ctx context.Context, params ListSnapshotsParams) (*Page[SnapshotInfo], error) {
	c, err := DefaultClient()
	if err != nil {
		return nil, err
	}
	return c.ListSnapshots(ctx, params)
}

// SnapshotTree walks a snapshot's lineage using the default client.
func SnapshotTree(ctx context.Context, params SnapshotTreeParams) (*Page[SnapshotTreeNode], error) {
	c, err := DefaultClient()
	if err != nil {
		return nil, err
	}
	return c.SnapshotTree(ctx, params)
}

// GetDrive fetches a drive by name using the default client. See
// [Client.GetDrive].
func GetDrive(ctx context.Context, name string) (*Drive, error) {
	c, err := DefaultClient()
	if err != nil {
		return nil, err
	}
	return c.GetDrive(ctx, name)
}

// GetOrCreateDrive uses the default client. See [Client.GetOrCreateDrive].
func GetOrCreateDrive(ctx context.Context, params GetOrCreateDriveParams) (*Drive, error) {
	c, err := DefaultClient()
	if err != nil {
		return nil, err
	}
	return c.GetOrCreateDrive(ctx, params)
}

// ListDrives lists drives using the default client. See [Client.ListDrives].
func ListDrives(ctx context.Context, params ListDrivesParams) (*Page[DriveInfo], error) {
	c, err := DefaultClient()
	if err != nil {
		return nil, err
	}
	return c.ListDrives(ctx, params)
}
