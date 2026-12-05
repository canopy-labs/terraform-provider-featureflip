package client

import (
	"context"
	"net/http"
)

// FlagPolicy is a project's flag policy: the key convention and required
// metadata every new flag must meet. The all-off shape is a project with none.
type FlagPolicy struct {
	// Separator is "Any", "Hyphen" or "Underscore" on the wire.
	Separator          string   `json:"separator"`
	Prefixes           []string `json:"prefixes"`
	Pattern            *string  `json:"pattern"`
	PatternExample     *string  `json:"patternExample"`
	PatternHelp        *string  `json:"patternHelp"`
	RequireDescription bool     `json:"requireDescription"`
	RequireOwner       bool     `json:"requireOwner"`
	RequireExpiry      bool     `json:"requireExpiry"`
	RequireTags        bool     `json:"requireTags"`
	// AllowedTags nil means no allow-list rule; the field is never omitted so a
	// PUT always replaces the whole policy.
	AllowedTags []string `json:"allowedTags"`
}

// ClearedFlagPolicy is the PUT body that switches every rule off.
func ClearedFlagPolicy() FlagPolicy {
	return FlagPolicy{Separator: "Any", Prefixes: []string{}}
}

func (c *Client) GetFlagPolicy(ctx context.Context, project string) (*FlagPolicy, error) {
	var out FlagPolicy
	if err := c.do(ctx, http.MethodGet, c.orgPath("projects", project, "flag-policy"), nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetFlagPolicy replaces the whole policy. It answers 204 with no body.
func (c *Client) SetFlagPolicy(ctx context.Context, project string, p FlagPolicy) error {
	if p.Prefixes == nil {
		p.Prefixes = []string{}
	}
	return c.do(ctx, http.MethodPut, c.orgPath("projects", project, "flag-policy"), nil, p, nil)
}
