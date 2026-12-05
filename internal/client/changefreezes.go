package client

import (
	"context"
	"net/http"
)

// Change freeze statuses. Status is time-based only: Upcoming before StartsAt,
// Active until EndsAt (or EndedAt, when ended early), Ended after.
const (
	FreezeUpcoming = "Upcoming"
	FreezeActive   = "Active"
	FreezeEnded    = "Ended"
)

// ChangeFreeze is a change freeze window as read back from the API. Project is
// the project's key, nil for an organization-wide window. Times are RFC 3339
// in UTC at microsecond precision.
type ChangeFreeze struct {
	ID                    string   `json:"id"`
	Project               *string  `json:"project"`
	Name                  string   `json:"name"`
	Reason                string   `json:"reason"`
	AllEnvironments       bool     `json:"allEnvironments"`
	EnvironmentKeys       []string `json:"environmentKeys"`
	EnvironmentIDs        []string `json:"environmentIds"`
	StartsAt              string   `json:"startsAt"`
	EndsAt                *string  `json:"endsAt"`
	EndedAt               *string  `json:"endedAt"`
	ScheduledChangePolicy string   `json:"scheduledChangePolicy"`
	Status                string   `json:"status"`
	Enforcing             bool     `json:"enforcing"`
	WontStartReason       *string  `json:"wontStartReason"`
}

// CreateChangeFreezeRequest: a nil Project is an organization-wide window; a nil
// StartsAt freezes now (and only then may EndsAt be nil, for an open-ended
// window). Nil fields are sent as JSON null, which the API reads as absent.
type CreateChangeFreezeRequest struct {
	Name                  string   `json:"name"`
	Reason                string   `json:"reason"`
	Project               *string  `json:"project"`
	AllEnvironments       *bool    `json:"allEnvironments"`
	EnvironmentKeys       []string `json:"environmentKeys"`
	StartsAt              *string  `json:"startsAt"`
	EndsAt                *string  `json:"endsAt"`
	ScheduledChangePolicy *string  `json:"scheduledChangePolicy"`
}

// UpdateChangeFreezeRequest is a PATCH: a nil field (JSON null) leaves that
// field as it is, so EndsAt cannot be cleared through it.
type UpdateChangeFreezeRequest struct {
	Name                  *string  `json:"name"`
	Reason                *string  `json:"reason"`
	AllEnvironments       *bool    `json:"allEnvironments"`
	EnvironmentKeys       []string `json:"environmentKeys"`
	StartsAt              *string  `json:"startsAt"`
	EndsAt                *string  `json:"endsAt"`
	ScheduledChangePolicy *string  `json:"scheduledChangePolicy"`
}

// Empty reports whether the PATCH would change nothing.
func (r UpdateChangeFreezeRequest) Empty() bool {
	return r.Name == nil && r.Reason == nil && r.AllEnvironments == nil && r.EnvironmentKeys == nil &&
		r.StartsAt == nil && r.EndsAt == nil && r.ScheduledChangePolicy == nil
}

func (c *Client) CreateChangeFreeze(ctx context.Context, req CreateChangeFreezeRequest) (*ChangeFreeze, error) {
	var out ChangeFreeze
	if err := c.do(ctx, http.MethodPost, c.orgPath("change-freezes"), nil, req, &out, Idempotent()); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetChangeFreeze also returns the window's ETag, for a later conditional update.
func (c *Client) GetChangeFreeze(ctx context.Context, id string) (*ChangeFreeze, string, error) {
	var out ChangeFreeze
	var etag string
	if err := c.do(ctx, http.MethodGet, c.orgPath("change-freezes", id), nil, nil, &out, captureETag(&etag)); err != nil {
		return nil, "", err
	}
	return &out, etag, nil
}

// UpdateChangeFreeze PATCHes the window. A non-empty etag is sent as If-Match,
// so a window edited since that read is refused with 412 instead of
// overwritten. It returns the updated window and its new ETag.
func (c *Client) UpdateChangeFreeze(ctx context.Context, id, etag string, req UpdateChangeFreezeRequest) (*ChangeFreeze, string, error) {
	var out ChangeFreeze
	var newETag string
	if err := c.do(ctx, http.MethodPatch, c.orgPath("change-freezes", id), nil, req, &out, ifMatch(etag), captureETag(&newETag)); err != nil {
		return nil, "", err
	}
	return &out, newETag, nil
}

// DeleteChangeFreeze removes a window that has not started; a running or ended
// one is refused (400).
func (c *Client) DeleteChangeFreeze(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, c.orgPath("change-freezes", id), nil, nil, nil)
}

// EndChangeFreeze ends a running window now; one that has not started or has
// already ended is refused (400).
func (c *Client) EndChangeFreeze(ctx context.Context, id string) (*ChangeFreeze, error) {
	var out ChangeFreeze
	if err := c.do(ctx, http.MethodPost, c.orgPath("change-freezes", id, "end"), nil, nil, &out, Idempotent()); err != nil {
		return nil, err
	}
	return &out, nil
}
