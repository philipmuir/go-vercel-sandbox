package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// A drive is a directory that outlives the sandboxes it is mounted into.
// It belongs to one project and one region, and a sandbox can only mount a
// drive in its own region. One sandbox at a time may mount a drive
// read-write; any number may mount a snapshot of it read-only.
//
// Create or fetch a drive, then pass its [Drive.Mount] in
// [CreateParams.Mounts]:
//
//	drive, err := client.GetOrCreateDrive(ctx, sandbox.GetOrCreateDriveParams{Name: "workspace", Region: "syd1"})
//	sb, err := client.Create(ctx, sandbox.CreateParams{
//		Region: "syd1",
//		Mounts: map[string]sandbox.Mount{"/workspace": drive.Mount()},
//	})

// driveSizeUnit is the block size a drive's maximum size must be a multiple of.
const driveSizeUnit = 4096

var validDriveName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func validateDriveName(name, kind string) error {
	if !validDriveName.MatchString(name) {
		return fmt.Errorf("sandbox: invalid %s name %q: must be 1 to 64 letters, digits, underscores or hyphens", kind, name)
	}
	return nil
}

// DriveInfo is a drive's metadata.
type DriveInfo struct {
	ID string
	// ParentDriveID and RootDriveID are set on a drive made by forking
	// another: the drive it was forked from and the first drive in that line.
	ParentDriveID string
	RootDriveID   string
	Name          string
	ProjectID     string
	Region        Region
	// MaxSizeBytes is the most the drive may hold. Storage is billed on what
	// is used, not on this.
	MaxSizeBytes int64
	// CurrentSessionID and CurrentSandboxName name the sandbox that has the
	// drive mounted read-write, when one does.
	CurrentSessionID   string
	CurrentSandboxName string
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

type wireDrive struct {
	ID                 string  `json:"id"`
	ParentDriveID      string  `json:"parentDriveId"`
	RootDriveID        string  `json:"rootDriveId"`
	Name               string  `json:"name"`
	ProjectID          string  `json:"projectId"`
	Region             string  `json:"region"`
	MaxSizeBytes       float64 `json:"maxSizeBytes"`
	CurrentSessionID   string  `json:"currentSessionId"`
	CurrentSandboxName string  `json:"currentSandboxName"`
	CreatedAt          msTime  `json:"createdAt"`
	UpdatedAt          msTime  `json:"updatedAt"`
}

func (w wireDrive) info() DriveInfo {
	region := Region(w.Region)
	if region == "" {
		region = DefaultRegion
	}
	return DriveInfo{
		ID: w.ID, ParentDriveID: w.ParentDriveID, RootDriveID: w.RootDriveID, Name: w.Name, ProjectID: w.ProjectID,
		Region: region, MaxSizeBytes: int64(w.MaxSizeBytes),
		CurrentSessionID: w.CurrentSessionID, CurrentSandboxName: w.CurrentSandboxName,
		CreatedAt: w.CreatedAt.Time, UpdatedAt: w.UpdatedAt.Time,
	}
}

type wireDriveResponse struct {
	Drive wireDrive `json:"drive"`
}

// Drive is a handle to a drive. Its metadata is what the API reported when
// the handle was made; fetch the drive again to see changes.
type Drive struct {
	c    *Client
	info DriveInfo
}

// Name is the drive's name, which is how sandboxes refer to it.
func (d *Drive) Name() string { return d.info.Name }

// Info returns the drive's metadata.
func (d *Drive) Info() DriveInfo { return d.info }

func (d *Drive) String() string { return fmt.Sprintf("Drive(%s)", d.info.Name) }

// Mount returns the value that mounts the drive read-write. Only one sandbox
// at a time can hold a drive this way.
func (d *Drive) Mount() Mount { return Mount{Drive: d.info.Name, Mode: MountReadWrite} }

// SnapshotMount returns the value that mounts a read-only copy of the drive,
// taken from its latest saved data when the sandbox starts and discarded when
// it stops. Any number of sandboxes can mount a drive this way at once.
func (d *Drive) SnapshotMount() Mount { return Mount{Drive: d.info.Name, Mode: MountSnapshot} }

func (c *Client) driveQuery() url.Values { return url.Values{"projectId": {c.projectID}} }

func drivePath(name string) string { return "/v1/drives/" + url.PathEscape(name) }

// GetDrive fetches a drive by name. A drive that does not exist is reported
// as an [*APIError] with status 404.
func (c *Client) GetDrive(ctx context.Context, name string) (*Drive, error) {
	if err := validateDriveName(name, "drive"); err != nil {
		return nil, err
	}
	var out wireDriveResponse
	if err := c.t.call(ctx, reqSpec{path: drivePath(name), query: c.driveQuery()}, &out); err != nil {
		return nil, err
	}
	return &Drive{c: c, info: out.Drive.info()}, nil
}

// GetOrCreateDriveParams describe a drive to fetch, or to create when no
// drive has the name.
type GetOrCreateDriveParams struct {
	// Name is 1 to 64 letters, digits, underscores or hyphens.
	Name string
	// Region the drive lives in. Empty leaves the API's default. It cannot be
	// changed afterwards, and applies only when the drive is created.
	Region Region
	// MaxSizeBytes caps what the drive may hold, in multiples of 4096. Zero
	// leaves the plan's default. The API refuses less than 1 GiB. It cannot
	// be changed afterwards.
	MaxSizeBytes int64
}

// GetOrCreateDrive returns the drive with the given name, creating it first
// if there is none. Region and MaxSizeBytes are used only on creation: check
// [Drive.Info] when an existing drive might differ.
func (c *Client) GetOrCreateDrive(ctx context.Context, params GetOrCreateDriveParams) (*Drive, error) {
	if err := validateDriveName(params.Name, "drive"); err != nil {
		return nil, err
	}
	if params.MaxSizeBytes < 0 || params.MaxSizeBytes%driveSizeUnit != 0 {
		return nil, fmt.Errorf("sandbox: drive MaxSizeBytes %d must be zero or a multiple of %d", params.MaxSizeBytes, driveSizeUnit)
	}
	body := map[string]any{"projectId": c.projectID}
	if params.Region != "" {
		body["region"] = string(params.Region)
	}
	if params.MaxSizeBytes > 0 {
		body["maxSizeBytes"] = params.MaxSizeBytes
	}
	var out wireDriveResponse
	if err := c.t.call(ctx, reqSpec{method: http.MethodPost, path: drivePath(params.Name), body: body}, &out); err != nil {
		return nil, err
	}
	return &Drive{c: c, info: out.Drive.info()}, nil
}

// ListDrivesParams filter and page a listing of drives.
type ListDrivesParams struct {
	// NamePrefix keeps the drives whose name starts with it.
	NamePrefix string
	// SortBy names the field to order by. Empty leaves the API's default.
	SortBy    string
	SortOrder SortOrder
	Limit     int
	Cursor    string
}

func (c *Client) drivePageQuery(sortBy string, order SortOrder, limit int) url.Values {
	query := c.driveQuery()
	if sortBy != "" {
		query.Set("sortBy", sortBy)
	}
	if order != "" {
		query.Set("sortOrder", string(order))
	}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	return query
}

// ListDrives returns one page of the project's drives.
func (c *Client) ListDrives(ctx context.Context, params ListDrivesParams) (*Page[DriveInfo], error) {
	query := c.drivePageQuery(params.SortBy, params.SortOrder, params.Limit)
	if params.NamePrefix != "" {
		query.Set("namePrefix", params.NamePrefix)
	}
	var fetch func(ctx context.Context, cursor string) (*Page[DriveInfo], error)
	fetch = func(ctx context.Context, cursor string) (*Page[DriveInfo], error) {
		q := cloneValues(query)
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var out struct {
			Drives     []wireDrive    `json:"drives"`
			Pagination wirePagination `json:"pagination"`
		}
		if err := c.t.call(ctx, reqSpec{path: "/v1/drives", query: q}, &out); err != nil {
			return nil, err
		}
		page := &Page[DriveInfo]{Next: out.Pagination.next(), fetch: fetch, Items: make([]DriveInfo, len(out.Drives))}
		for i := range out.Drives {
			page.Items[i] = out.Drives[i].info()
		}
		return page, nil
	}
	return fetch(ctx, params.Cursor)
}

// Fork makes a new, independent drive holding this drive's saved data. A
// drive that has never been written cannot be forked.
func (d *Drive) Fork(ctx context.Context, name string) (*Drive, error) {
	return d.c.forkDrive(ctx, drivePath(d.info.Name)+"/fork", name)
}

func (c *Client) forkDrive(ctx context.Context, path, name string) (*Drive, error) {
	if err := validateDriveName(name, "drive"); err != nil {
		return nil, err
	}
	var out wireDriveResponse
	err := c.t.call(ctx, reqSpec{method: http.MethodPost, path: path, query: c.driveQuery(), body: map[string]any{"name": name}}, &out)
	if err != nil {
		return nil, err
	}
	return &Drive{c: c, info: out.Drive.info()}, nil
}

// Delete deletes the drive, its data and its named snapshots. It is refused
// while a sandbox has the drive mounted read-write.
func (d *Drive) Delete(ctx context.Context) error {
	if d.info.ID == "" {
		return errors.New("sandbox: drive has no ID")
	}
	return d.c.t.call(ctx, reqSpec{method: http.MethodDelete, path: drivePath(d.info.ID), query: d.c.driveQuery()}, nil)
}

// DriveSnapshotInfo is the metadata of a named drive snapshot.
type DriveSnapshotInfo struct {
	ID        string
	Name      string
	DriveID   string
	DriveName string
	ProjectID string
	Region    Region
	// MaxSizeBytes is the drive's cap; SizeBytes is what the snapshot holds.
	MaxSizeBytes int64
	SizeBytes    int64
	CreatedAt    time.Time
}

type wireDriveSnapshot struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	DriveID      string  `json:"driveId"`
	DriveName    string  `json:"driveName"`
	ProjectID    string  `json:"projectId"`
	Region       string  `json:"region"`
	MaxSizeBytes float64 `json:"maxSizeBytes"`
	SizeBytes    float64 `json:"sizeBytes"`
	CreatedAt    msTime  `json:"createdAt"`
}

func (w wireDriveSnapshot) info() DriveSnapshotInfo {
	return DriveSnapshotInfo{
		ID: w.ID, Name: w.Name, DriveID: w.DriveID, DriveName: w.DriveName, ProjectID: w.ProjectID,
		Region: Region(w.Region), MaxSizeBytes: int64(w.MaxSizeBytes), SizeBytes: int64(w.SizeBytes), CreatedAt: w.CreatedAt.Time,
	}
}

type wireDriveSnapshotResponse struct {
	Snapshot wireDriveSnapshot `json:"snapshot"`
}

// DriveSnapshot is a named, read-only version of a drive. It is kept until
// deleted, and later writes to the drive do not change it.
type DriveSnapshot struct {
	c    *Client
	info DriveSnapshotInfo
}

// Name is the snapshot's name within its drive.
func (s *DriveSnapshot) Name() string { return s.info.Name }

// Info returns the snapshot's metadata.
func (s *DriveSnapshot) Info() DriveSnapshotInfo { return s.info }

func (s *DriveSnapshot) String() string {
	return fmt.Sprintf("DriveSnapshot(%s/%s)", s.info.DriveName, s.info.Name)
}

// Mount returns the value that mounts this snapshot read-only. Any number of
// sandboxes can mount it at once.
func (s *DriveSnapshot) Mount() Mount {
	return Mount{Drive: s.info.DriveName, Snapshot: s.info.Name, Mode: MountSnapshot}
}

func (s *DriveSnapshot) path() string {
	return drivePath(s.info.DriveName) + "/snapshots/" + url.PathEscape(s.info.Name)
}

// Fork makes a new, independent drive holding this snapshot's data.
func (s *DriveSnapshot) Fork(ctx context.Context, name string) (*Drive, error) {
	return s.c.forkDrive(ctx, s.path()+"/fork", name)
}

// Delete deletes the snapshot. The drive is not affected.
func (s *DriveSnapshot) Delete(ctx context.Context) error {
	if s.info.DriveID == "" || s.info.ID == "" {
		return errors.New("sandbox: drive snapshot has no ID")
	}
	path := drivePath(s.info.DriveID) + "/snapshots/" + url.PathEscape(s.info.ID)
	return s.c.t.call(ctx, reqSpec{method: http.MethodDelete, path: path, query: s.c.driveQuery()}, nil)
}

// Snapshot saves a named, read-only version of the drive. It holds the
// drive's saved data: stop the sandbox writing to the drive first if the
// latest writes must be included.
func (d *Drive) Snapshot(ctx context.Context, name string) (*DriveSnapshot, error) {
	if err := validateDriveName(name, "drive snapshot"); err != nil {
		return nil, err
	}
	var out wireDriveSnapshotResponse
	body := map[string]any{"projectId": d.c.projectID, "name": name}
	if err := d.c.t.call(ctx, reqSpec{method: http.MethodPost, path: drivePath(d.info.Name) + "/snapshots", body: body}, &out); err != nil {
		return nil, err
	}
	return &DriveSnapshot{c: d.c, info: out.Snapshot.info()}, nil
}

// GetSnapshot fetches one of the drive's named snapshots.
func (d *Drive) GetSnapshot(ctx context.Context, name string) (*DriveSnapshot, error) {
	if err := validateDriveName(name, "drive snapshot"); err != nil {
		return nil, err
	}
	var out wireDriveSnapshotResponse
	path := drivePath(d.info.Name) + "/snapshots/" + url.PathEscape(name)
	if err := d.c.t.call(ctx, reqSpec{path: path, query: d.c.driveQuery()}, &out); err != nil {
		return nil, err
	}
	return &DriveSnapshot{c: d.c, info: out.Snapshot.info()}, nil
}

// ListDriveSnapshotsParams page a listing of a drive's named snapshots.
type ListDriveSnapshotsParams struct {
	// SortBy names the field to order by. Empty leaves the API's default.
	SortBy    string
	SortOrder SortOrder
	Limit     int
	Cursor    string
}

// ListSnapshots returns one page of the drive's named snapshots. For a
// handle that can be mounted, forked or deleted, pass an entry's Name to
// [Drive.GetSnapshot].
func (d *Drive) ListSnapshots(ctx context.Context, params ListDriveSnapshotsParams) (*Page[DriveSnapshotInfo], error) {
	query := d.c.drivePageQuery(params.SortBy, params.SortOrder, params.Limit)
	path := drivePath(d.info.Name) + "/snapshots"
	var fetch func(ctx context.Context, cursor string) (*Page[DriveSnapshotInfo], error)
	fetch = func(ctx context.Context, cursor string) (*Page[DriveSnapshotInfo], error) {
		q := cloneValues(query)
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var out struct {
			Snapshots  []wireDriveSnapshot `json:"snapshots"`
			Pagination wirePagination      `json:"pagination"`
		}
		if err := d.c.t.call(ctx, reqSpec{path: path, query: q}, &out); err != nil {
			return nil, err
		}
		page := &Page[DriveSnapshotInfo]{Next: out.Pagination.next(), fetch: fetch, Items: make([]DriveSnapshotInfo, len(out.Snapshots))}
		for i := range out.Snapshots {
			page.Items[i] = out.Snapshots[i].info()
		}
		return page, nil
	}
	return fetch(ctx, params.Cursor)
}
