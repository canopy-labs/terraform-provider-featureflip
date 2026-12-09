package client

import (
	"context"
	"net/http"
)

type Environment struct {
	ID                  string  `json:"id"`
	Key                 string  `json:"key"`
	Name                string  `json:"name"`
	Color               *string `json:"color"`
	SortOrder           int64   `json:"sortOrder"`
	RequireChangeReason bool    `json:"requireChangeReason"`
	RequireConfirmation bool    `json:"requireConfirmation"`
	RequireApproval     bool    `json:"requireApproval"`
	RequiredApprovals   int64   `json:"requiredApprovals"`
	MinApproverRole     string  `json:"minApproverRole"`
	// MinBypassRole is nil when no role may skip approval.
	MinBypassRole *string `json:"minBypassRole"`
}

// The critical-environment and approval settings are pointers: nil is sent as
// null, which means the default on create and leave-unchanged on update.
// ClearMinBypassRole is how "nobody may bypass" is written; the API refuses it
// together with MinBypassRole.

type CreateEnvironmentRequest struct {
	Key                 string  `json:"key"`
	Name                string  `json:"name"`
	Color               *string `json:"color"`
	SortOrder           int64   `json:"sortOrder"`
	RequireChangeReason *bool   `json:"requireChangeReason"`
	RequireConfirmation *bool   `json:"requireConfirmation"`
	RequireApproval     *bool   `json:"requireApproval"`
	RequiredApprovals   *int64  `json:"requiredApprovals"`
	MinApproverRole     *string `json:"minApproverRole"`
	MinBypassRole       *string `json:"minBypassRole"`
	ClearMinBypassRole  bool    `json:"clearMinBypassRole,omitempty"`
}

type UpdateEnvironmentRequest struct {
	Name                string  `json:"name"`
	Color               *string `json:"color"`
	SortOrder           int64   `json:"sortOrder"`
	RequireChangeReason *bool   `json:"requireChangeReason"`
	RequireConfirmation *bool   `json:"requireConfirmation"`
	RequireApproval     *bool   `json:"requireApproval"`
	RequiredApprovals   *int64  `json:"requiredApprovals"`
	MinApproverRole     *string `json:"minApproverRole"`
	MinBypassRole       *string `json:"minBypassRole"`
	ClearMinBypassRole  bool    `json:"clearMinBypassRole,omitempty"`
}

func (c *Client) CreateEnvironment(ctx context.Context, project string, req CreateEnvironmentRequest) (*Environment, error) {
	var out Environment
	if err := c.do(ctx, http.MethodPost, c.orgPath("projects", project, "environments"), nil, req, &out, Idempotent()); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) GetEnvironment(ctx context.Context, project, key string, opts ...Option) (*Environment, error) {
	var out Environment
	if err := c.do(ctx, http.MethodGet, c.orgPath("projects", project, "environments", key), nil, nil, &out, opts...); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) UpdateEnvironment(ctx context.Context, project, key string, req UpdateEnvironmentRequest, opts ...Option) error {
	return c.do(ctx, http.MethodPut, c.orgPath("projects", project, "environments", key), nil, req, nil, opts...)
}

func (c *Client) DeleteEnvironment(ctx context.Context, project, key string) error {
	return c.do(ctx, http.MethodDelete, c.orgPath("projects", project, "environments", key), nil, nil, nil)
}
