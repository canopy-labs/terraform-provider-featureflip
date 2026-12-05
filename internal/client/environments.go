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
}

// The two critical-environment settings are pointers: nil is sent as null,
// which means false on create and leave-unchanged on update.

type CreateEnvironmentRequest struct {
	Key                 string  `json:"key"`
	Name                string  `json:"name"`
	Color               *string `json:"color"`
	SortOrder           int64   `json:"sortOrder"`
	RequireChangeReason *bool   `json:"requireChangeReason"`
	RequireConfirmation *bool   `json:"requireConfirmation"`
}

type UpdateEnvironmentRequest struct {
	Name                string  `json:"name"`
	Color               *string `json:"color"`
	SortOrder           int64   `json:"sortOrder"`
	RequireChangeReason *bool   `json:"requireChangeReason"`
	RequireConfirmation *bool   `json:"requireConfirmation"`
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
