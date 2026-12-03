package sandbox

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"sync"
)

// Snapshot is a saved copy of a sandbox's filesystem. It is safe for
// concurrent use.
type Snapshot struct {
	c    *Client
	mu   sync.Mutex
	data wireSnapshot
}

// ID is the snapshot's identifier.
func (s *Snapshot) ID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.ID
}

// Info returns the snapshot's metadata as last reported by the API.
func (s *Snapshot) Info() SnapshotInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.info()
}

// Delete deletes the snapshot.
func (s *Snapshot) Delete(ctx context.Context) error {
	var out wireSnapshotResponse
	err := s.c.t.call(ctx, reqSpec{method: http.MethodDelete, path: "/v2/sandboxes/snapshots/" + url.PathEscape(s.ID())}, &out)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.data = out.Snapshot
	s.mu.Unlock()
	return nil
}

// GetSnapshot fetches a snapshot by ID.
func (c *Client) GetSnapshot(ctx context.Context, snapshotID string) (*Snapshot, error) {
	if snapshotID == "" {
		return nil, errors.New("sandbox: snapshot ID is required")
	}
	var out wireSnapshotResponse
	if err := c.t.call(ctx, reqSpec{path: "/v2/sandboxes/snapshots/" + url.PathEscape(snapshotID)}, &out); err != nil {
		return nil, err
	}
	return &Snapshot{c: c, data: out.Snapshot}, nil
}

// ListSnapshotsParams filter and page a listing of snapshots.
type ListSnapshotsParams struct {
	// Name keeps the snapshots of one sandbox.
	Name      string
	Limit     int
	Cursor    string
	SortOrder SortOrder
}

// ListSnapshots returns one page of the project's snapshots.
func (c *Client) ListSnapshots(ctx context.Context, params ListSnapshotsParams) (*Page[SnapshotInfo], error) {
	query := c.listQuery(params.Name, params.Limit, params.SortOrder)
	var fetch func(ctx context.Context, cursor string) (*Page[SnapshotInfo], error)
	fetch = func(ctx context.Context, cursor string) (*Page[SnapshotInfo], error) {
		q := cloneValues(query)
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var out struct {
			Snapshots  []wireSnapshot `json:"snapshots"`
			Pagination wirePagination `json:"pagination"`
		}
		if err := c.t.call(ctx, reqSpec{path: "/v2/sandboxes/snapshots", query: q}, &out); err != nil {
			return nil, err
		}
		page := &Page[SnapshotInfo]{Next: out.Pagination.next(), fetch: fetch, Items: make([]SnapshotInfo, len(out.Snapshots))}
		for i := range out.Snapshots {
			page.Items[i] = out.Snapshots[i].info()
		}
		return page, nil
	}
	return fetch(ctx, params.Cursor)
}

// SnapshotTreeParams select a walk through a snapshot's lineage.
type SnapshotTreeParams struct {
	// SnapshotID anchors the walk.
	SnapshotID string
	// Limit is the most nodes to return per page.
	Limit int
	// SortOrder is [SortAscending] for descendants and [SortDescending] for
	// ancestors.
	SortOrder SortOrder
}

// SnapshotTree returns one page of a snapshot's lineage. The page's Next
// cursor is the snapshot ID the following page is anchored at.
func (c *Client) SnapshotTree(ctx context.Context, params SnapshotTreeParams) (*Page[SnapshotTreeNode], error) {
	if params.SnapshotID == "" {
		return nil, errors.New("sandbox: snapshot ID is required")
	}
	query := url.Values{"project": {c.projectID}}
	if params.Limit > 0 {
		query.Set("limit", strconv.Itoa(params.Limit))
	}
	if params.SortOrder != "" {
		query.Set("sortOrder", string(params.SortOrder))
	}
	var fetch func(ctx context.Context, snapshotID string) (*Page[SnapshotTreeNode], error)
	fetch = func(ctx context.Context, snapshotID string) (*Page[SnapshotTreeNode], error) {
		q := cloneValues(query)
		q.Set("snapshotId", snapshotID)
		var out struct {
			Snapshots  []wireSnapshotTreeNode `json:"snapshots"`
			Pagination wirePagination         `json:"pagination"`
		}
		if err := c.t.call(ctx, reqSpec{path: "/v2/sandboxes/snapshots/tree", query: q}, &out); err != nil {
			return nil, err
		}
		page := &Page[SnapshotTreeNode]{Next: out.Pagination.next(), fetch: fetch, Items: make([]SnapshotTreeNode, len(out.Snapshots))}
		for i, n := range out.Snapshots {
			node := SnapshotTreeNode{Snapshot: n.Snapshot.info(), Count: n.Count, Siblings: make([]SnapshotInfo, len(n.Siblings))}
			for j := range n.Siblings {
				node.Siblings[j] = n.Siblings[j].info()
			}
			page.Items[i] = node
		}
		return page, nil
	}
	return fetch(ctx, params.SnapshotID)
}
