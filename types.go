package sandbox

import (
	"context"
	"encoding/json"
	"iter"
	"time"
)

// Ptr returns a pointer to v. It is a convenience for optional fields where
// the zero value is meaningful, such as a snapshot expiration of zero.
func Ptr[T any](v T) *T { return &v }

// Status is the lifecycle state of a sandbox or session. The API may add
// states, so values other than the constants below can appear.
type Status string

const (
	StatusPending      Status = "pending"
	StatusRunning      Status = "running"
	StatusStopping     Status = "stopping"
	StatusStopped      Status = "stopped"
	StatusFailed       Status = "failed"
	StatusAborted      Status = "aborted"
	StatusSnapshotting Status = "snapshotting"
)

// StopReason says why a session stopped. The API may add reasons.
type StopReason string

const (
	StopReasonRequested StopReason = "requested"
	StopReasonSnapshot  StopReason = "snapshot"
	StopReasonTimeout   StopReason = "timeout"
	StopReasonExited    StopReason = "exited"
	StopReasonError     StopReason = "error"
)

// Region is where a sandbox or snapshot lives, such as "iad1". Any region
// string the API accepts may be used.
type Region string

// DefaultRegion is the region a sandbox runs in when none is requested.
const DefaultRegion Region = "iad1"

// Architecture is the CPU architecture a sandbox runs on.
type Architecture string

const (
	ArchitectureAMD64 Architecture = "amd64"
	ArchitectureARM64 Architecture = "arm64"
)

// Persistence says what a sandbox keeps between sessions.
type Persistence int

const (
	// PersistenceDefault leaves the choice to the API.
	PersistenceDefault Persistence = iota
	// PersistenceOff keeps nothing: the sandbox is gone once it stops.
	PersistenceOff
	// PersistenceOn snapshots the filesystem on stop and restores it on resume.
	PersistenceOn
	// PersistenceProcesses also preserves running processes across stops.
	PersistenceProcesses
)

func (p Persistence) wire() any {
	switch p {
	case PersistenceOff:
		return false
	case PersistenceOn:
		return true
	case PersistenceProcesses:
		return "processes"
	}
	return nil
}

// MountMode is how a drive is attached to a sandbox.
type MountMode string

const (
	MountReadWrite MountMode = "read-write"
	MountSnapshot  MountMode = "snapshot"
)

// Mount attaches a drive at a path inside the sandbox.
type Mount struct {
	// Drive is the name of the drive.
	Drive string `json:"drive"`
	// Snapshot names one of the drive's named snapshots to mount instead of
	// the drive itself. It requires Mode [MountSnapshot]. Empty with that
	// mode mounts a copy taken when the sandbox starts.
	Snapshot string `json:"snapshot,omitempty"`
	// Mode defaults to [MountReadWrite].
	Mode MountMode `json:"mode,omitempty"`
}

// KeepLastSnapshots is a snapshot retention policy.
type KeepLastSnapshots struct {
	// Count is how many of the most recent snapshots to keep.
	Count int
	// Expiration, when set, is how long kept snapshots live.
	Expiration *time.Duration
	// DeleteEvicted, when set, says whether snapshots pushed out of the
	// window are deleted.
	DeleteEvicted *bool
}

func (k *KeepLastSnapshots) wire() map[string]any {
	m := map[string]any{"count": k.Count}
	if k.Expiration != nil {
		m["expiration"] = k.Expiration.Milliseconds()
	}
	if k.DeleteEvicted != nil {
		m["deleteEvicted"] = *k.DeleteEvicted
	}
	return m
}

// ManagedCredentials opts a sandbox into Vercel-managed credentials, injected
// by the network layer without exposing tokens inside the sandbox.
type ManagedCredentials struct {
	// NPM injects the team's npm credentials into package installs.
	NPM bool
}

// Source is what a new sandbox is created from: a [GitSource], a
// [TarballSource] or a [SnapshotSource].
type Source interface {
	sourceWire() map[string]any
}

// GitSource clones a git repository into the sandbox.
type GitSource struct {
	URL string
	// Depth limits the clone to that many commits when positive.
	Depth int
	// Revision is a branch, tag or commit to check out.
	Revision string
	// Username and Password authenticate against a private repository.
	Username string
	Password string
}

func (s GitSource) sourceWire() map[string]any {
	m := map[string]any{"type": "git", "url": s.URL}
	if s.Depth > 0 {
		m["depth"] = s.Depth
	}
	if s.Revision != "" {
		m["revision"] = s.Revision
	}
	if s.Username != "" || s.Password != "" {
		m["username"] = s.Username
		m["password"] = s.Password
	}
	return m
}

// TarballSource extracts a tarball fetched from a URL into the sandbox.
type TarballSource struct {
	URL string
}

func (s TarballSource) sourceWire() map[string]any {
	return map[string]any{"type": "tarball", "url": s.URL}
}

// SnapshotSource starts the sandbox from a snapshot. A snapshot already
// defines its image and architecture, so those must be left unset.
type SnapshotSource struct {
	SnapshotID string
}

func (s SnapshotSource) sourceWire() map[string]any {
	return map[string]any{"type": "snapshot", "snapshotId": s.SnapshotID}
}

// NetworkTransfer counts bytes in and out of a session.
type NetworkTransfer struct {
	Ingress int64 `json:"ingress"`
	Egress  int64 `json:"egress"`
}

// Route maps an exposed port to its public URL.
type Route struct {
	URL       string `json:"url"`
	Subdomain string `json:"subdomain"`
	Port      int    `json:"port"`
}

// Info is the metadata of a sandbox. Optional values the API did not send
// are left at their zero value.
type Info struct {
	Name                       string
	Persistent                 bool
	Region                     Region
	FailoverRegions            []Region
	NetworkID                  string
	VCPUs                      int
	Memory                     int // MB
	Image                      string
	Architecture               Architecture
	Timeout                    time.Duration
	NetworkPolicy              *NetworkPolicy
	TotalEgressBytes           int64
	TotalIngressBytes          int64
	TotalActiveCPUDuration     time.Duration
	TotalDuration              time.Duration
	CreatedAt                  time.Time
	UpdatedAt                  time.Time
	ExpiresAt                  time.Time
	StatusUpdatedAt            time.Time
	CurrentSessionID           string
	CurrentSnapshotID          string
	Status                     Status
	Cwd                        string
	Tags                       map[string]string
	Mounts                     map[string]Mount
	SnapshotExpiration         *time.Duration
	ExpiryNotificationLeadTime time.Duration
	KeepLastSnapshots          *KeepLastSnapshots
}

// SessionInfo is the metadata of one session: a single run of a sandbox's
// virtual machine.
type SessionInfo struct {
	ID                string
	Memory            int // MB
	VCPUs             int
	Region            Region
	Timeout           time.Duration
	Status            Status
	Cwd               string
	RequestedAt       time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
	StartedAt         time.Time
	RequestedStopAt   time.Time
	StoppedAt         time.Time
	AbortedAt         time.Time
	SnapshottedAt     time.Time
	StopReason        StopReason
	Duration          time.Duration
	SourceSnapshotID  string
	InteractivePort   int
	NetworkPolicy     *NetworkPolicy
	ActiveCPUDuration time.Duration
	NetworkTransfer   *NetworkTransfer
}

// SnapshotStatus is the state of a snapshot.
type SnapshotStatus string

const (
	SnapshotCreated SnapshotStatus = "created"
	SnapshotDeleted SnapshotStatus = "deleted"
	SnapshotFailed  SnapshotStatus = "failed"
)

// SnapshotInfo is the metadata of a snapshot.
type SnapshotInfo struct {
	ID              string
	SourceSessionID string
	Region          Region
	Regions         []Region
	Status          SnapshotStatus
	SizeBytes       int64
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ExpiresAt       time.Time
	LastUsedAt      time.Time
	CreationMethod  string
	ParentID        string
}

// SnapshotTreeNode is one step in a snapshot's lineage.
type SnapshotTreeNode struct {
	Snapshot SnapshotInfo
	Siblings []SnapshotInfo
	// Count is the number of siblings, as reported by the API.
	Count string
}

// SortOrder orders list results.
type SortOrder string

const (
	SortAscending  SortOrder = "asc"
	SortDescending SortOrder = "desc"
)

// Page is one page of a listing.
type Page[T any] struct {
	// Items are the entries on this page.
	Items []T
	// Next is the cursor of the following page, empty on the last one.
	Next string

	fetch func(ctx context.Context, cursor string) (*Page[T], error)
}

// NextPage fetches the page after this one. It returns nil, nil on the last
// page.
func (p *Page[T]) NextPage(ctx context.Context) (*Page[T], error) {
	if p.Next == "" || p.fetch == nil {
		return nil, nil
	}
	return p.fetch(ctx, p.Next)
}

// All iterates over the items of this page and every page after it, fetching
// pages as needed. Iteration stops at the first error.
func (p *Page[T]) All(ctx context.Context) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		for page := p; page != nil; {
			for _, item := range page.Items {
				if !yield(item, nil) {
					return
				}
			}
			next, err := page.NextPage(ctx)
			if err != nil {
				yield(zero, err)
				return
			}
			page = next
		}
	}
}

// msTime decodes a timestamp in epoch milliseconds.
type msTime struct{ time.Time }

func (t *msTime) UnmarshalJSON(b []byte) error {
	var ms *float64
	if err := json.Unmarshal(b, &ms); err != nil {
		return err
	}
	if ms == nil {
		t.Time = time.Time{}
		return nil
	}
	t.Time = time.UnixMilli(int64(*ms))
	return nil
}

// msDur decodes a duration in milliseconds.
type msDur time.Duration

func (d *msDur) UnmarshalJSON(b []byte) error {
	var ms *float64
	if err := json.Unmarshal(b, &ms); err != nil {
		return err
	}
	if ms == nil {
		*d = 0
		return nil
	}
	*d = msDur(time.Duration(*ms * float64(time.Millisecond)))
	return nil
}
