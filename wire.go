package sandbox

import "time"

// The types in this file mirror the JSON the Sandbox API returns. Unknown
// fields are ignored and missing ones are left at their zero value.

type wireSession struct {
	ID                  string           `json:"id"`
	Memory              float64          `json:"memory"`
	VCPUs               float64          `json:"vcpus"`
	Region              string           `json:"region"`
	Timeout             msDur            `json:"timeout"`
	Status              string           `json:"status"`
	RequestedAt         msTime           `json:"requestedAt"`
	StartedAt           msTime           `json:"startedAt"`
	RequestedStopAt     msTime           `json:"requestedStopAt"`
	StoppedAt           msTime           `json:"stoppedAt"`
	StopReason          string           `json:"stopReason"`
	AbortedAt           msTime           `json:"abortedAt"`
	Duration            msDur            `json:"duration"`
	SourceSnapshotID    string           `json:"sourceSnapshotId"`
	SnapshottedAt       msTime           `json:"snapshottedAt"`
	CreatedAt           msTime           `json:"createdAt"`
	Cwd                 string           `json:"cwd"`
	UpdatedAt           msTime           `json:"updatedAt"`
	InteractivePort     float64          `json:"interactivePort"`
	NetworkPolicy       *NetworkPolicy   `json:"networkPolicy"`
	ActiveCPUDurationMs msDur            `json:"activeCpuDurationMs"`
	NetworkTransfer     *NetworkTransfer `json:"networkTransfer"`
}

func (w *wireSession) info() SessionInfo {
	return SessionInfo{
		ID:                w.ID,
		Memory:            int(w.Memory),
		VCPUs:             int(w.VCPUs),
		Region:            Region(w.Region),
		Timeout:           time.Duration(w.Timeout),
		Status:            Status(w.Status),
		Cwd:               w.Cwd,
		RequestedAt:       w.RequestedAt.Time,
		CreatedAt:         w.CreatedAt.Time,
		UpdatedAt:         w.UpdatedAt.Time,
		StartedAt:         w.StartedAt.Time,
		RequestedStopAt:   w.RequestedStopAt.Time,
		StoppedAt:         w.StoppedAt.Time,
		AbortedAt:         w.AbortedAt.Time,
		SnapshottedAt:     w.SnapshottedAt.Time,
		StopReason:        StopReason(w.StopReason),
		Duration:          time.Duration(w.Duration),
		SourceSnapshotID:  w.SourceSnapshotID,
		InteractivePort:   int(w.InteractivePort),
		NetworkPolicy:     w.NetworkPolicy,
		ActiveCPUDuration: time.Duration(w.ActiveCPUDurationMs),
		NetworkTransfer:   w.NetworkTransfer,
	}
}

type wireKeepLast struct {
	Count         float64 `json:"count"`
	Expiration    *msDur  `json:"expiration"`
	DeleteEvicted *bool   `json:"deleteEvicted"`
}

type wireSandbox struct {
	Name                       string            `json:"name"`
	Persistent                 bool              `json:"persistent"`
	Region                     string            `json:"region"`
	FailoverRegions            []Region          `json:"failoverRegions"`
	NetworkID                  string            `json:"networkId"`
	VCPUs                      float64           `json:"vcpus"`
	Memory                     float64           `json:"memory"`
	Image                      string            `json:"image"`
	Architecture               string            `json:"architecture"`
	Timeout                    msDur             `json:"timeout"`
	NetworkPolicy              *NetworkPolicy    `json:"networkPolicy"`
	TotalEgressBytes           float64           `json:"totalEgressBytes"`
	TotalIngressBytes          float64           `json:"totalIngressBytes"`
	TotalActiveCPUDurationMs   msDur             `json:"totalActiveCpuDurationMs"`
	TotalDurationMs            msDur             `json:"totalDurationMs"`
	CreatedAt                  msTime            `json:"createdAt"`
	UpdatedAt                  msTime            `json:"updatedAt"`
	ExpiresAt                  msTime            `json:"expiresAt"`
	CurrentSessionID           string            `json:"currentSessionId"`
	CurrentSnapshotID          string            `json:"currentSnapshotId"`
	Status                     string            `json:"status"`
	StatusUpdatedAt            msTime            `json:"statusUpdatedAt"`
	Cwd                        string            `json:"cwd"`
	Tags                       map[string]string `json:"tags"`
	Mounts                     map[string]Mount  `json:"mounts"`
	SnapshotExpiration         *msDur            `json:"snapshotExpiration"`
	ExpiryNotificationLeadTime msDur             `json:"expiryNotificationLeadTime"`
	KeepLastSnapshots          *wireKeepLast     `json:"keepLastSnapshots"`
}

func (w *wireSandbox) info() Info {
	info := Info{
		Name:                       w.Name,
		Persistent:                 w.Persistent,
		Region:                     Region(w.Region),
		FailoverRegions:            w.FailoverRegions,
		NetworkID:                  w.NetworkID,
		VCPUs:                      int(w.VCPUs),
		Memory:                     int(w.Memory),
		Image:                      w.Image,
		Architecture:               Architecture(w.Architecture),
		Timeout:                    time.Duration(w.Timeout),
		NetworkPolicy:              w.NetworkPolicy,
		TotalEgressBytes:           int64(w.TotalEgressBytes),
		TotalIngressBytes:          int64(w.TotalIngressBytes),
		TotalActiveCPUDuration:     time.Duration(w.TotalActiveCPUDurationMs),
		TotalDuration:              time.Duration(w.TotalDurationMs),
		CreatedAt:                  w.CreatedAt.Time,
		UpdatedAt:                  w.UpdatedAt.Time,
		ExpiresAt:                  w.ExpiresAt.Time,
		StatusUpdatedAt:            w.StatusUpdatedAt.Time,
		CurrentSessionID:           w.CurrentSessionID,
		CurrentSnapshotID:          w.CurrentSnapshotID,
		Status:                     Status(w.Status),
		Cwd:                        w.Cwd,
		Tags:                       w.Tags,
		ExpiryNotificationLeadTime: time.Duration(w.ExpiryNotificationLeadTime),
	}
	if w.Mounts != nil {
		info.Mounts = make(map[string]Mount, len(w.Mounts))
		for path, m := range w.Mounts {
			// "read-only" is the old name for a snapshot mount.
			switch m.Mode {
			case "read-only":
				m.Mode = MountSnapshot
			case "":
				m.Mode = MountReadWrite
			}
			info.Mounts[path] = m
		}
	}
	if w.SnapshotExpiration != nil {
		info.SnapshotExpiration = Ptr(time.Duration(*w.SnapshotExpiration))
	}
	if k := w.KeepLastSnapshots; k != nil {
		info.KeepLastSnapshots = &KeepLastSnapshots{Count: int(k.Count), DeleteEvicted: k.DeleteEvicted}
		if k.Expiration != nil {
			info.KeepLastSnapshots.Expiration = Ptr(time.Duration(*k.Expiration))
		}
	}
	return info
}

type wireSnapshot struct {
	ID              string   `json:"id"`
	SourceSessionID string   `json:"sourceSessionId"`
	Region          string   `json:"region"`
	Regions         []Region `json:"regions"`
	Status          string   `json:"status"`
	SizeBytes       float64  `json:"sizeBytes"`
	ExpiresAt       msTime   `json:"expiresAt"`
	CreatedAt       msTime   `json:"createdAt"`
	UpdatedAt       msTime   `json:"updatedAt"`
	LastUsedAt      msTime   `json:"lastUsedAt"`
	CreationMethod  string   `json:"creationMethod"`
	ParentID        string   `json:"parentId"`
}

func (w *wireSnapshot) info() SnapshotInfo {
	return SnapshotInfo{
		ID:              w.ID,
		SourceSessionID: w.SourceSessionID,
		Region:          Region(w.Region),
		Regions:         w.Regions,
		Status:          SnapshotStatus(w.Status),
		SizeBytes:       int64(w.SizeBytes),
		CreatedAt:       w.CreatedAt.Time,
		UpdatedAt:       w.UpdatedAt.Time,
		ExpiresAt:       w.ExpiresAt.Time,
		LastUsedAt:      w.LastUsedAt.Time,
		CreationMethod:  w.CreationMethod,
		ParentID:        w.ParentID,
	}
}

type wireCommand struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Args       []string `json:"args"`
	Cwd        string   `json:"cwd"`
	SessionID  string   `json:"sessionId"`
	ExitCode   *int     `json:"exitCode"`
	DurationMs msDur    `json:"durationMs"`
	StartedAt  msTime   `json:"startedAt"`
}

type wirePagination struct {
	Count float64 `json:"count"`
	Next  *string `json:"next"`
}

func (p wirePagination) next() string {
	if p.Next == nil {
		return ""
	}
	return *p.Next
}

type wireSandboxAndSession struct {
	Sandbox wireSandbox `json:"sandbox"`
	Session wireSession `json:"session"`
	Routes  []Route     `json:"routes"`
	Resumed bool        `json:"resumed"`
}

type wireSessionResponse struct {
	Session wireSession `json:"session"`
}

type wireStopResponse struct {
	Session  wireSession   `json:"session"`
	Sandbox  *wireSandbox  `json:"sandbox"`
	Snapshot *wireSnapshot `json:"snapshot"`
}

type wireUpdateResponse struct {
	Sandbox wireSandbox `json:"sandbox"`
	Routes  []Route     `json:"routes"`
}

type wireCommandResponse struct {
	Command      *wireCommand `json:"command"`
	BytesWritten *int64       `json:"bytesWritten"`
}

type wireSnapshotResponse struct {
	Snapshot wireSnapshot `json:"snapshot"`
	Session  *wireSession `json:"session"`
}

type wireSnapshotTreeNode struct {
	Snapshot wireSnapshot   `json:"snapshot"`
	Siblings []wireSnapshot `json:"siblings"`
	Count    string         `json:"count"`
}

// wireLogLine is one record of a command or log stream. Data is a string for
// stdout and stderr, and an object for the "error" stream.
type wireLogLine struct {
	Stream  string       `json:"stream"`
	Data    rawJSON      `json:"data"`
	Command *wireCommand `json:"command"`
}

type rawJSON []byte

func (r *rawJSON) UnmarshalJSON(b []byte) error {
	*r = append((*r)[:0], b...)
	return nil
}
