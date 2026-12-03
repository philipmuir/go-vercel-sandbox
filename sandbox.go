package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// CreateParams describe a sandbox to create. Every field is optional.
type CreateParams struct {
	// Name of the sandbox. The API generates one when empty.
	Name string
	// Source to populate the sandbox from. Nil starts from an empty sandbox.
	Source Source
	// Ports to expose publicly, up to 15.
	Ports []int
	// Timeout before the sandbox stops on its own.
	Timeout time.Duration
	// VCPUs is the number of virtual CPUs. Memory scales with it.
	VCPUs int
	// Persistent says what is kept between sessions.
	Persistent Persistence
	// Image is the base image, such as "vercel/sandbox/node:24".
	Image string
	// Architecture of the CPU. Must be empty with a SnapshotSource.
	Architecture Architecture
	// NetworkPolicy restricts network access. Nil leaves the default.
	NetworkPolicy *NetworkPolicy
	// NetworkID places the sandbox in a Secure Compute network.
	NetworkID string
	// Env sets environment variables for every command.
	Env map[string]string
	// Tags are key-value labels, usable as a filter in List.
	Tags map[string]string
	// SnapshotExpiration, when set, is how long this sandbox's snapshots
	// live. Zero means they never expire.
	SnapshotExpiration *time.Duration
	// ExpiryNotificationLeadTime is how long before a session times out the
	// "sandbox.session.expiring" webhook is sent.
	ExpiryNotificationLeadTime time.Duration
	// KeepLastSnapshots sets a snapshot retention policy.
	KeepLastSnapshots *KeepLastSnapshots
	// Mounts attaches drives, keyed by the path to mount them at.
	Mounts map[string]Mount
	// Region to run in, and regions to fail over to.
	Region          Region
	FailoverRegions []Region
	// Credentials opts into Vercel-managed credentials.
	Credentials *ManagedCredentials
	// OnResume is called whenever the sandbox is resumed from a stopped
	// state through this handle, before the operation that triggered the
	// resume is retried.
	OnResume func(ctx context.Context, sb *Sandbox) error
}

func mountsWire(mounts map[string]Mount) map[string]Mount {
	out := make(map[string]Mount, len(mounts))
	for p, m := range mounts {
		if m.Mode == "" {
			m.Mode = MountReadWrite
		}
		out[p] = m
	}
	return out
}

func (p *CreateParams) validate() error {
	if _, ok := p.Source.(SnapshotSource); ok && (p.Image != "" || p.Architecture != "") {
		return errors.New("sandbox: Image and Architecture cannot be set with a SnapshotSource; the snapshot already defines them")
	}
	if p.NetworkPolicy != nil {
		return p.NetworkPolicy.Validate()
	}
	return nil
}

// commonBody holds the fields shared by create and fork requests.
func (p *CreateParams) commonBody() map[string]any {
	body := map[string]any{}
	if p.Name != "" {
		body["name"] = p.Name
	}
	if p.Timeout > 0 {
		body["timeout"] = p.Timeout.Milliseconds()
	}
	if p.VCPUs > 0 {
		body["resources"] = map[string]any{"vcpus": p.VCPUs}
	}
	if v := p.Persistent.wire(); v != nil {
		body["persistent"] = v
	}
	if p.Image != "" {
		body["image"] = p.Image
	}
	if p.NetworkPolicy != nil {
		body["networkPolicy"] = p.NetworkPolicy
	}
	if p.NetworkID != "" {
		body["networkId"] = p.NetworkID
	}
	if p.Env != nil {
		body["env"] = p.Env
	}
	if p.Tags != nil {
		body["tags"] = p.Tags
	}
	if p.SnapshotExpiration != nil {
		body["snapshotExpiration"] = p.SnapshotExpiration.Milliseconds()
	}
	if p.ExpiryNotificationLeadTime > 0 {
		body["expiryNotificationLeadTime"] = p.ExpiryNotificationLeadTime.Milliseconds()
	}
	if p.KeepLastSnapshots != nil {
		body["keepLastSnapshots"] = p.KeepLastSnapshots.wire()
	}
	if p.Mounts != nil {
		body["mounts"] = mountsWire(p.Mounts)
	}
	if p.Region != "" {
		body["region"] = p.Region
	}
	if p.FailoverRegions != nil {
		body["failoverRegions"] = p.FailoverRegions
	}
	return body
}

// Create creates a sandbox and starts its first session.
func (c *Client) Create(ctx context.Context, params CreateParams) (*Sandbox, error) {
	if err := params.validate(); err != nil {
		return nil, err
	}
	body := params.commonBody()
	body["projectId"] = c.projectID
	ports := params.Ports
	if ports == nil {
		ports = []int{}
	}
	body["ports"] = ports
	if params.Source != nil {
		body["source"] = params.Source.sourceWire()
	}
	if params.Architecture != "" {
		body["architecture"] = params.Architecture
	}
	if params.Credentials != nil && params.Credentials.NPM {
		body["credentials"] = map[string]any{"npm": true}
	}
	var out wireSandboxAndSession
	if err := c.t.call(ctx, reqSpec{method: http.MethodPost, path: "/v3/sandboxes", body: body}, &out); err != nil {
		return nil, err
	}
	return newSandbox(c, &out, params.OnResume), nil
}

// ForkParams describe a fork: a new sandbox copied from an existing one's
// configuration and current snapshot. Drive mounts are not copied.
type ForkParams struct {
	// SourceSandbox is the name of the sandbox to fork.
	SourceSandbox string
	// CreateParams overrides parts of the copied configuration. Source,
	// Architecture and Credentials do not apply to a fork.
	CreateParams
}

// Fork creates a new sandbox from an existing one.
func (c *Client) Fork(ctx context.Context, params ForkParams) (*Sandbox, error) {
	if params.SourceSandbox == "" {
		return nil, errors.New("sandbox: fork: SourceSandbox is required")
	}
	if params.NetworkPolicy != nil {
		if err := params.NetworkPolicy.Validate(); err != nil {
			return nil, err
		}
	}
	body := params.commonBody()
	if params.Ports != nil {
		body["ports"] = params.Ports
	}
	var out wireSandboxAndSession
	err := c.t.call(ctx, reqSpec{
		method: http.MethodPost,
		path:   "/v2/sandboxes/" + url.PathEscape(params.SourceSandbox) + "/fork",
		query:  url.Values{"projectId": {c.projectID}},
		body:   body,
	}, &out)
	if err != nil {
		return nil, err
	}
	return newSandbox(c, &out, params.OnResume), nil
}

// GetParams select a sandbox to fetch.
type GetParams struct {
	// Name of the sandbox.
	Name string
	// Resume, when set, says whether a stopped sandbox is started again.
	// Nil leaves the choice to the API.
	Resume *bool
	// OnResume is called when fetching resumed the sandbox, and on later
	// resumes through the returned handle.
	OnResume func(ctx context.Context, sb *Sandbox) error
}

func (c *Client) getSandbox(ctx context.Context, name string, resume *bool) (*wireSandboxAndSession, error) {
	query := url.Values{"projectId": {c.projectID}}
	if resume != nil {
		query.Set("resume", strconv.FormatBool(*resume))
	}
	var out wireSandboxAndSession
	if err := c.t.call(ctx, reqSpec{path: "/v2/sandboxes/" + url.PathEscape(name), query: query, stream: true}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Get fetches a sandbox by name. A sandbox that does not exist gives an
// error for which errors.Is(err, fs.ErrNotExist) is true.
func (c *Client) Get(ctx context.Context, params GetParams) (*Sandbox, error) {
	if params.Name == "" {
		return nil, errors.New("sandbox: get: Name is required")
	}
	out, err := c.getSandbox(ctx, params.Name, params.Resume)
	if err != nil {
		return nil, err
	}
	sb := newSandbox(c, out, params.OnResume)
	if out.Resumed && params.OnResume != nil {
		if err := params.OnResume(ctx, sb); err != nil {
			return nil, err
		}
	}
	return sb, nil
}

// GetOrCreateParams describe a sandbox to fetch by name, or to create when
// it does not exist.
type GetOrCreateParams struct {
	CreateParams
	// Resume is passed to Get; see [GetParams].
	Resume *bool
	// OnCreate is called when the sandbox had to be created.
	OnCreate func(ctx context.Context, sb *Sandbox) error
}

// GetOrCreate returns the sandbox named params.Name, creating it from params
// when it does not exist. If the sandbox exists but its snapshot has expired,
// it is deleted and created again. With an empty Name it always creates.
func (c *Client) GetOrCreate(ctx context.Context, params GetOrCreateParams) (*Sandbox, error) {
	create := func() (*Sandbox, error) {
		sb, err := c.Create(ctx, params.CreateParams)
		if err != nil {
			return nil, err
		}
		if params.OnCreate != nil {
			if err := params.OnCreate(ctx, sb); err != nil {
				return nil, err
			}
		}
		return sb, nil
	}
	if params.Name == "" {
		return create()
	}
	sb, err := c.Get(ctx, GetParams{Name: params.Name, Resume: params.Resume, OnResume: params.OnResume})
	if err == nil {
		return sb, nil
	}
	status, code, ok := apiErrorStatus(err)
	switch {
	case ok && status == http.StatusNotFound:
		return create()
	case ok && status == http.StatusGone && code == "snapshot_not_found":
		// Tolerate a 404: a concurrent caller already cleaned it up.
		if derr := c.deleteSandbox(ctx, params.Name, false); derr != nil {
			if s, _, ok := apiErrorStatus(derr); !ok || s != http.StatusNotFound {
				return nil, derr
			}
		}
		return create()
	}
	return nil, err
}

// ListParams filter and order a listing of sandboxes.
type ListParams struct {
	// Limit is the page size.
	Limit int
	// SortBy is "createdAt", "name" or "statusUpdatedAt".
	SortBy    string
	SortOrder SortOrder
	// NamePrefix keeps sandboxes whose name starts with it.
	NamePrefix string
	// Cursor resumes a listing from [Page.Next].
	Cursor string
	// Tags filters by tag. Only a single key-value pair is supported.
	Tags map[string]string
}

// List returns one page of the project's sandboxes. Use [Page.All] to walk
// every page.
func (c *Client) List(ctx context.Context, params ListParams) (*Page[Info], error) {
	if len(params.Tags) > 1 {
		return nil, errors.New("sandbox: filtering by multiple tags is not supported; pass a single tag")
	}
	query := url.Values{"project": {c.projectID}}
	if params.Limit > 0 {
		query.Set("limit", strconv.Itoa(params.Limit))
	}
	if params.SortBy != "" {
		query.Set("sortBy", params.SortBy)
	}
	if params.SortOrder != "" {
		query.Set("sortOrder", string(params.SortOrder))
	}
	if params.NamePrefix != "" {
		query.Set("namePrefix", params.NamePrefix)
	}
	for k, v := range params.Tags {
		query.Set("tags", k+":"+v)
	}
	var fetch func(ctx context.Context, cursor string) (*Page[Info], error)
	fetch = func(ctx context.Context, cursor string) (*Page[Info], error) {
		q := cloneValues(query)
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var out struct {
			Sandboxes  []wireSandbox  `json:"sandboxes"`
			Pagination wirePagination `json:"pagination"`
		}
		if err := c.t.call(ctx, reqSpec{path: "/v2/sandboxes", query: q}, &out); err != nil {
			return nil, err
		}
		page := &Page[Info]{Next: out.Pagination.next(), fetch: fetch, Items: make([]Info, len(out.Sandboxes))}
		for i := range out.Sandboxes {
			page.Items[i] = out.Sandboxes[i].info()
		}
		return page, nil
	}
	return fetch(ctx, params.Cursor)
}

func cloneValues(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for k, vs := range v {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

func (c *Client) deleteSandbox(ctx context.Context, name string, deleteOrphanSnapshots bool) error {
	query := url.Values{"projectId": {c.projectID}}
	if deleteOrphanSnapshots {
		query.Set("deleteOrphanSnapshots", "true")
	}
	return c.t.call(ctx, reqSpec{method: http.MethodDelete, path: "/v2/sandboxes/" + url.PathEscape(name), query: query}, nil)
}

// Sandbox is a named sandbox. It outlives the sessions that run it:
// operations that need a running session resume a stopped sandbox
// transparently, once, and then retry. Use [Sandbox.Session] to pin
// operations to the current session instead.
//
// A Sandbox is safe for concurrent use.
type Sandbox struct {
	c        *Client
	onResume func(ctx context.Context, sb *Sandbox) error
	fs       *FileSystem

	mu          sync.Mutex
	data        wireSandbox
	session     *Session
	resuming    *resumeCall
	defaultUser *UserInfo
}

type resumeCall struct {
	done chan struct{}
	err  error
}

func newSandbox(c *Client, out *wireSandboxAndSession, onResume func(context.Context, *Sandbox) error) *Sandbox {
	sb := &Sandbox{c: c, onResume: onResume, data: out.Sandbox}
	if out.Session.ID != "" {
		sb.session = newSession(c, out.Session, out.Routes)
	}
	sb.fs = &FileSystem{ec: sb}
	return sb
}

// Name is the sandbox's name.
func (sb *Sandbox) Name() string {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.data.Name
}

// Info returns the sandbox's metadata as last reported by the API.
func (sb *Sandbox) Info() Info {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.data.info()
}

// Session returns the sandbox's current session, or nil when it has none.
// The session changes when the sandbox is resumed.
func (sb *Sandbox) Session() *Session {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.session
}

// FS returns a file-system view of the sandbox, with the familiar
// operations of package os.
func (sb *Sandbox) FS() *FileSystem { return sb.fs }

// Domain returns the public URL for an exposed port.
func (sb *Sandbox) Domain(port int) (string, error) {
	s := sb.Session()
	if s == nil {
		return "", errors.New("sandbox: no active session")
	}
	return s.Domain(port)
}

// Routes returns the public URLs of the current session's exposed ports.
func (sb *Sandbox) Routes() []Route {
	if s := sb.Session(); s != nil {
		return s.Routes()
	}
	return nil
}

// resume restarts the sandbox and installs the new session. stale is the
// session the caller found unusable. Concurrent callers share one request,
// and a caller whose stale session has already been replaced needs none.
func (sb *Sandbox) resume(ctx context.Context, stale *Session) error {
	sb.mu.Lock()
	if sb.session != nil && sb.session != stale {
		sb.mu.Unlock()
		return nil
	}
	if call := sb.resuming; call != nil {
		sb.mu.Unlock()
		select {
		case <-call.done:
			return call.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	call := &resumeCall{done: make(chan struct{})}
	sb.resuming = call
	name := sb.data.Name
	sb.mu.Unlock()

	out, err := sb.c.getSandbox(ctx, name, Ptr(true))
	if err == nil {
		sb.mu.Lock()
		sb.data = out.Sandbox
		sb.session = newSession(sb.c, out.Session, out.Routes)
		sb.mu.Unlock()
		if out.Resumed && sb.onResume != nil {
			err = sb.onResume(ctx, sb)
		}
	}

	sb.mu.Lock()
	sb.resuming = nil
	sb.mu.Unlock()
	call.err = err
	close(call.done)
	return err
}

// needsResume reports the errors that mean the session is gone or going.
func needsResume(err error) bool {
	status, code, ok := apiErrorStatus(err)
	if !ok {
		return false
	}
	return status == http.StatusGone ||
		(status == http.StatusUnprocessableEntity && (code == "sandbox_stopping" || code == "sandbox_snapshotting"))
}

// withResume runs fn against the current session. If the session turns out
// to be stopped, the sandbox is resumed and fn is run once more.
func (sb *Sandbox) withResume(ctx context.Context, fn func(s *Session) (retryable bool, err error)) error {
	s := sb.Session()
	if s == nil {
		if err := sb.resume(ctx, nil); err != nil {
			return err
		}
		s = sb.Session()
	}
	retryable, err := fn(s)
	if err == nil || !retryable || !needsResume(err) {
		return err
	}
	if rerr := sb.resume(ctx, s); rerr != nil {
		return rerr
	}
	_, err = fn(sb.Session())
	return err
}

// RunCommand runs a command and waits for it to exit. See
// [Session.RunCommand].
func (sb *Sandbox) RunCommand(ctx context.Context, params RunCommandParams) (*CommandFinished, error) {
	var fin *CommandFinished
	err := sb.withResume(ctx, func(s *Session) (bool, error) {
		var started bool
		var err error
		fin, started, err = s.runCommand(ctx, params)
		// A command that started is never run a second time.
		return !started, err
	})
	return fin, err
}

// StartCommand starts a command without waiting for it. See
// [Session.StartCommand].
func (sb *Sandbox) StartCommand(ctx context.Context, params RunCommandParams) (*Command, error) {
	var cmd *Command
	err := sb.withResume(ctx, func(s *Session) (bool, error) {
		var err error
		cmd, err = s.StartCommand(ctx, params)
		return true, err
	})
	return cmd, err
}

// GetCommand returns a handle to a command started earlier in the current
// session.
func (sb *Sandbox) GetCommand(ctx context.Context, cmdID string) (*Command, error) {
	var cmd *Command
	err := sb.withResume(ctx, func(s *Session) (bool, error) {
		var err error
		cmd, err = s.GetCommand(ctx, cmdID)
		return true, err
	})
	return cmd, err
}

// MkDir creates a directory. See [Session.MkDir].
func (sb *Sandbox) MkDir(ctx context.Context, path string) error {
	return sb.withResume(ctx, func(s *Session) (bool, error) { return true, s.MkDir(ctx, path) })
}

// OpenInteractive opens an interactive terminal endpoint.
func (sb *Sandbox) OpenInteractive(ctx context.Context) (*InteractiveSession, error) {
	var out *InteractiveSession
	err := sb.withResume(ctx, func(s *Session) (bool, error) {
		var err error
		out, err = s.OpenInteractive(ctx)
		return true, err
	})
	return out, err
}

// ReadFile opens a file in the sandbox for reading. See [Session.ReadFile].
func (sb *Sandbox) ReadFile(ctx context.Context, file ReadFileParams) (io.ReadCloser, error) {
	var rc io.ReadCloser
	err := sb.withResume(ctx, func(s *Session) (bool, error) {
		var err error
		rc, err = s.ReadFile(ctx, file)
		return true, err
	})
	return rc, err
}

// ReadFileBytes reads a whole file from the sandbox into memory.
func (sb *Sandbox) ReadFileBytes(ctx context.Context, file ReadFileParams) ([]byte, error) {
	return readAllFile(ctx, sb, file)
}

// DownloadFile copies a file from the sandbox to dst on the local disk and
// returns dst as an absolute path.
func (sb *Sandbox) DownloadFile(ctx context.Context, src ReadFileParams, dst string, opts DownloadOptions) (string, error) {
	return downloadFile(ctx, sb, src, dst, opts)
}

// WriteFiles writes files into the sandbox. See [Session.WriteFiles]. Files
// supplied through a Reader cannot be replayed, so an upload that used one
// is not retried after a resume.
func (sb *Sandbox) WriteFiles(ctx context.Context, files []File) error {
	replayable := true
	for _, f := range files {
		if f.Reader != nil {
			replayable = false
		}
	}
	return sb.withResume(ctx, func(s *Session) (bool, error) { return replayable, s.WriteFiles(ctx, files) })
}

// Stop stops the sandbox's current session. A persistent sandbox is
// snapshotted and can be resumed later.
func (sb *Sandbox) Stop(ctx context.Context) (*StopResult, error) {
	s := sb.Session()
	if s == nil {
		return nil, errors.New("sandbox: no active session to stop")
	}
	res, data, err := s.stop(ctx)
	if err != nil {
		return nil, err
	}
	if data != nil {
		sb.mu.Lock()
		sb.data = *data
		sb.mu.Unlock()
	}
	return res, nil
}

// UpdateNetworkPolicy replaces the network policy of the running session
// and returns the policy now in effect. To also save it for future sessions,
// use [Sandbox.Update].
func (sb *Sandbox) UpdateNetworkPolicy(ctx context.Context, policy *NetworkPolicy) (*NetworkPolicy, error) {
	err := sb.withResume(ctx, func(s *Session) (bool, error) { return true, s.UpdateNetworkPolicy(ctx, policy) })
	if err != nil {
		return nil, err
	}
	return sb.Session().Info().NetworkPolicy, nil
}

// ExtendTimeout adds d to the time the current session may keep running.
func (sb *Sandbox) ExtendTimeout(ctx context.Context, d time.Duration) error {
	return sb.withResume(ctx, func(s *Session) (bool, error) { return true, s.ExtendTimeout(ctx, d) })
}

// Snapshot captures the sandbox's filesystem. Taking a snapshot stops the
// current session.
func (sb *Sandbox) Snapshot(ctx context.Context, params SnapshotParams) (*Snapshot, error) {
	var snap *Snapshot
	err := sb.withResume(ctx, func(s *Session) (bool, error) {
		var err error
		snap, err = s.Snapshot(ctx, params)
		return true, err
	})
	return snap, err
}

// UpdateParams change a sandbox's configuration. Only the fields that are
// set are sent; everything else is left as it is.
type UpdateParams struct {
	Persistent Persistence
	// VCPUs changes the CPU count; memory follows at 2048 MB per vCPU.
	VCPUs int
	// Timeout is saved for future sessions. If it is longer than the running
	// session's, that session is extended by the difference.
	Timeout time.Duration
	// NetworkPolicy is applied to the running session and saved.
	NetworkPolicy *NetworkPolicy
	// NetworkID moves the sandbox to a Secure Compute network. A pointer to
	// the empty string removes it from Secure Compute.
	NetworkID *string
	// Tags, when non-nil, replace all tags. An empty map removes them.
	Tags map[string]string
	// Ports, when non-nil, replace the exposed ports.
	Ports                      []int
	SnapshotExpiration         *time.Duration
	ExpiryNotificationLeadTime time.Duration
	// KeepLastSnapshots sets the retention policy; ClearKeepLastSnapshots
	// removes it.
	KeepLastSnapshots      *KeepLastSnapshots
	ClearKeepLastSnapshots bool
	// CurrentSnapshotID points the sandbox at another snapshot.
	CurrentSnapshotID string
	Region            Region
	// FailoverRegions, when non-nil, replace the failover regions. An empty
	// slice removes them.
	FailoverRegions []Region
	// Mounts, when non-nil, replace all mounts from the next session. An
	// empty map removes them.
	Mounts map[string]Mount
}

// Update changes the sandbox's configuration. The running session is
// adjusted first (timeout, network policy), then the configuration is saved
// for future sessions. The steps are not atomic: a later failure keeps the
// changes already made. Update does not resume a stopped sandbox.
func (sb *Sandbox) Update(ctx context.Context, params UpdateParams) error {
	if params.NetworkPolicy != nil {
		if err := params.NetworkPolicy.Validate(); err != nil {
			return err
		}
	}
	s := sb.Session()
	if s != nil {
		info := s.Info()
		if params.Timeout > 0 && info.Status == StatusRunning {
			if increment := params.Timeout - info.Timeout; increment > 0 {
				if err := s.ExtendTimeout(ctx, increment); err != nil {
					status, code, ok := apiErrorStatus(err)
					gone := ok && (status == http.StatusGone || (status == http.StatusUnprocessableEntity && code == "sandbox_stopping"))
					if !gone {
						return err
					}
				}
			}
		}
		if params.NetworkPolicy != nil {
			switch info.Status {
			case StatusStopped, StatusStopping, StatusAborted, StatusFailed:
			default:
				if err := s.UpdateNetworkPolicy(ctx, params.NetworkPolicy); err != nil {
					return err
				}
			}
		}
	}

	body := map[string]any{}
	if v := params.Persistent.wire(); v != nil {
		body["persistent"] = v
	}
	if params.VCPUs > 0 {
		body["resources"] = map[string]any{"vcpus": params.VCPUs, "memory": params.VCPUs * 2048}
	}
	if params.Timeout > 0 {
		body["timeout"] = params.Timeout.Milliseconds()
	}
	if params.NetworkPolicy != nil {
		body["networkPolicy"] = params.NetworkPolicy
	}
	if params.NetworkID != nil {
		if *params.NetworkID == "" {
			body["networkId"] = nil
		} else {
			body["networkId"] = *params.NetworkID
		}
	}
	if params.Tags != nil {
		body["tags"] = params.Tags
	}
	if params.Ports != nil {
		body["ports"] = params.Ports
	}
	if params.SnapshotExpiration != nil {
		body["snapshotExpiration"] = params.SnapshotExpiration.Milliseconds()
	}
	if params.ExpiryNotificationLeadTime > 0 {
		body["expiryNotificationLeadTime"] = params.ExpiryNotificationLeadTime.Milliseconds()
	}
	if params.ClearKeepLastSnapshots {
		body["keepLastSnapshots"] = nil
	} else if params.KeepLastSnapshots != nil {
		body["keepLastSnapshots"] = params.KeepLastSnapshots.wire()
	}
	if params.CurrentSnapshotID != "" {
		body["currentSnapshotId"] = params.CurrentSnapshotID
	}
	if params.Region != "" {
		body["region"] = params.Region
	}
	if params.FailoverRegions != nil {
		body["failoverRegions"] = params.FailoverRegions
	}
	if params.Mounts != nil {
		body["mounts"] = mountsWire(params.Mounts)
	}

	var out wireUpdateResponse
	err := sb.c.t.call(ctx, reqSpec{
		method: http.MethodPatch,
		path:   "/v2/sandboxes/" + url.PathEscape(sb.Name()),
		query:  url.Values{"projectId": {sb.c.projectID}},
		body:   body,
	}, &out)
	if err != nil {
		return err
	}
	sb.mu.Lock()
	sb.data = out.Sandbox
	sb.mu.Unlock()
	if params.Ports != nil && out.Routes != nil && s != nil {
		s.setRoutes(out.Routes)
	}
	return nil
}

// DeleteParams are options for deleting a sandbox.
type DeleteParams struct {
	// DeleteOrphanSnapshots also deletes snapshots no other sandbox uses.
	DeleteOrphanSnapshots bool
}

// Delete deletes the sandbox.
func (sb *Sandbox) Delete(ctx context.Context, params DeleteParams) error {
	return sb.c.deleteSandbox(ctx, sb.Name(), params.DeleteOrphanSnapshots)
}

// ListSessionsParams page through a sandbox's sessions.
type ListSessionsParams struct {
	Limit     int
	Cursor    string
	SortOrder SortOrder
}

// ListSessions returns one page of the sandbox's sessions.
func (sb *Sandbox) ListSessions(ctx context.Context, params ListSessionsParams) (*Page[SessionInfo], error) {
	query := sb.c.listQuery(sb.Name(), params.Limit, params.SortOrder)
	var fetch func(ctx context.Context, cursor string) (*Page[SessionInfo], error)
	fetch = func(ctx context.Context, cursor string) (*Page[SessionInfo], error) {
		q := cloneValues(query)
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var out struct {
			Sessions   []wireSession  `json:"sessions"`
			Pagination wirePagination `json:"pagination"`
		}
		if err := sb.c.t.call(ctx, reqSpec{path: "/v2/sandboxes/sessions", query: q}, &out); err != nil {
			return nil, err
		}
		page := &Page[SessionInfo]{Next: out.Pagination.next(), fetch: fetch, Items: make([]SessionInfo, len(out.Sessions))}
		for i := range out.Sessions {
			page.Items[i] = out.Sessions[i].info()
		}
		return page, nil
	}
	return fetch(ctx, params.Cursor)
}

// ListSnapshots returns one page of the sandbox's snapshots.
func (sb *Sandbox) ListSnapshots(ctx context.Context, params ListSnapshotsParams) (*Page[SnapshotInfo], error) {
	params.Name = sb.Name()
	return sb.c.ListSnapshots(ctx, params)
}

func (c *Client) listQuery(name string, limit int, order SortOrder) url.Values {
	query := url.Values{"project": {c.projectID}}
	if name != "" {
		query.Set("name", name)
	}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	if order != "" {
		query.Set("sortOrder", string(order))
	}
	return query
}

func (sb *Sandbox) String() string { return fmt.Sprintf("Sandbox(%s)", sb.Name()) }
