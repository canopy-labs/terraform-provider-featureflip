package provider

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

// Optimistic concurrency (#9). Each Read keeps the ETag of what it read in
// the resource's private state, and Update sends it back as If-Match on its
// first write. A change made in Featureflip between that read (the refresh
// behind a plan) and the apply then fails the write with 412, instead of being
// silently overwritten.
//
// Only the PUTs of the flag, flag-environment, environment, segment, webhook
// and flag-trigger resources accept If-Match; the API refuses it (400) on every
// other write, so it is never sent there. Private state with no ETag (state
// written by an older provider version, an import not yet refreshed, an
// environment with no flag configuration yet) sends no If-Match.

// Private-state keys. Values are JSON strings holding the ETag as the API
// sent it, quotes included.
const (
	privateETag          = "etag"
	privateTargetingETag = "targeting_etag"
)

// providerData matches the framework's private-state type, which lives in an
// internal package and can't be named here.
type providerData[T any] interface {
	*T
	GetKey(ctx context.Context, key string) ([]byte, diag.Diagnostics)
	SetKey(ctx context.Context, key string, value []byte) diag.Diagnostics
}

// storedETag returns the ETag kept under key, or "" when there is none.
func storedETag[T any, P providerData[T]](ctx context.Context, p P, key string) string {
	if p == nil {
		return ""
	}
	raw, d := p.GetKey(ctx, key)
	if d.HasError() || len(raw) == 0 {
		return ""
	}
	var etag string
	if err := json.Unmarshal(raw, &etag); err != nil {
		return ""
	}
	return etag
}

// storeETag keeps etag under key; an empty etag removes the key, so a later
// Update sends no If-Match rather than a stale one. A nil p (a resource method
// called directly, outside the framework) stores nothing.
func storeETag[T any, P providerData[T]](ctx context.Context, p P, key, etag string, diags *diag.Diagnostics) {
	if p == nil {
		return
	}
	var raw []byte
	if etag != "" {
		raw, _ = json.Marshal(etag)
	}
	diags.Append(p.SetKey(ctx, key, raw)...)
}

// addWriteError reports a failed write under summary, unless it is a 412: the
// object changed in Featureflip since Terraform last read it, which gets its
// own diagnostic naming the resource type and key.
func addWriteError(diags *diag.Diagnostics, summary, resourceType, key string, err error) {
	if client.IsPreconditionFailed(err) {
		diags.AddError(
			fmt.Sprintf("%s %q changed in Featureflip since Terraform last read it", resourceType, key),
			"It was changed in Featureflip (the dashboard, the API or another tool) after the refresh this plan was made from, "+
				"so applying the plan would have overwritten that change. Nothing was written to it. Run terraform plan "+
				"again to see the change, then apply.",
		)
		return
	}
	diags.AddError(summary, err.Error())
}
