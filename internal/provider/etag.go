package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

// Optimistic concurrency (#9). Each Read keeps the ETag of what it read in
// the resource's private state, and Update sends it back as If-Match on its
// first write. A change made in Featureflip between that read (the refresh
// behind a plan) and the apply then fails the write with 412, instead of being
// silently overwritten.
//
// The ETag covers the whole object, including what Terraform doesn't keep in
// state (a webhook's failure count and secrets, a trigger's last firing). So a
// 412 is only a conflict if an attribute changed: Update then re-reads the
// object, maps it as Read would, and compares it with the state the plan was
// made from and with the plan (conflicts). With no conflict the write is
// retried once with the new ETag; a second 412 is reported, not retried.
//
// The ETag kept is always one read with a GET. A write's response ETag is
// computed from the server's in-memory result, whose timestamps are finer than
// the database keeps (the flag-trigger PUT's updatedAt), so it can differ from
// the next GET's for the same object.
//
// Only the PUTs of the flag, flag-environment, environment, segment, webhook
// and flag-trigger resources accept If-Match, and the change-freeze PATCH
// (featureflip_change_freeze keeps its ETag under the same key and runs its own
// re-check); the API refuses it (400) on every other write, so it is never
// sent there. Private state with no ETag (state written by an older provider
// version, an import not yet refreshed, an environment with no flag
// configuration yet) sends no If-Match.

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

// errReported stands for a failure already added to the diagnostics.
var errReported = errors.New("reported in diagnostics")

const conflictDetail = "It was changed in Featureflip (the dashboard, the API or another tool) after the refresh this plan was made from, " +
	"so applying the plan would have overwritten that change. Nothing was written to it. Run terraform plan " +
	"again to see the change, then apply."

func conflictSummary(resourceType, key string) string {
	return fmt.Sprintf("%s %q changed in Featureflip since Terraform last read it", resourceType, key)
}

// addWriteError reports a failed write under summary, unless it is a 412: the
// object changed in Featureflip since Terraform last read it, which gets its
// own diagnostic naming the resource type and key.
func addWriteError(diags *diag.Diagnostics, summary, resourceType, key string, err error) {
	if client.IsPreconditionFailed(err) {
		diags.AddError(conflictSummary(resourceType, key), conflictDetail)
		return
	}
	diags.AddError(summary, err.Error())
}

// keepPriorState records the state the update started from. An Update that
// fails before writing anything must call it: the framework otherwise records
// the planned state, as if the update had been applied.
func keepPriorState(req resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.State.Raw = req.State.Raw.Copy()
}

// keepPlanAfterWrite handles a call after a successful write failing, such as
// the read-back: the write stands, so the apply must not fail on it. It
// records the planned state, with values only known after the apply recorded
// as null, drops the ETags kept under etagKeys (the next refresh reads them
// again, and the actual values with them), and warns.
func keepPlanAfterWrite(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse, summary string, err error, etagKeys ...string) {
	raw, terr := tftypes.Transform(req.Plan.Raw, func(_ *tftypes.AttributePath, v tftypes.Value) (tftypes.Value, error) {
		if v.IsKnown() {
			return v, nil
		}
		return tftypes.NewValue(v.Type(), nil), nil
	})
	if terr != nil {
		resp.Diagnostics.AddError(summary, fmt.Sprintf("%s\n\nRecording the planned state also failed: %s", err, terr))
		return
	}
	resp.State.Raw = raw
	for _, k := range etagKeys {
		storeETag(ctx, resp.Private, k, "", &resp.Diagnostics)
	}
	resp.Diagnostics.AddWarning(summary, err.Error()+"\n\nThe update itself was applied. Terraform recorded the planned values "+
		"(values only known after the apply as null); the next refresh reads the actual ones.")
}

// writeIfUnchanged runs write with etag as If-Match. On a 412 it calls reread,
// which returns the object mapped as Read would map it from req.State, and its
// new ETag, and looks for conflicts (see conflicts). With none, write runs once
// more with the new ETag and its error is returned. With some, the conflict
// diagnostic names them. A second 412 is never retried: the object is read
// once more to say whether something Terraform manages changed, or only values
// Featureflip maintains itself. etag is generic because flag_environment keeps
// two.
//
// A 412 always comes before anything is written, so whenever proceed is false
// the prior state has been kept.
func writeIfUnchanged[E any](ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse, resourceType, key string, etag E,
	write func(ifMatch E) error, reread func() (current any, etag E, err error),
) (proceed bool, err error) {
	err = write(etag)
	if !client.IsPreconditionFailed(err) {
		return true, err
	}
	changed, newETag, ok := recheck(ctx, req, resp, resourceType, key, reread)
	if ok && len(changed) == 0 {
		tflog.Info(ctx, "If-Match failed on a change to nothing Terraform manages; retrying with the new ETag",
			map[string]any{"resource_type": resourceType, "key": key})
		err = write(newETag)
		if !client.IsPreconditionFailed(err) {
			return true, err
		}
		if changed, _, ok = recheck(ctx, req, resp, resourceType, key, reread); ok && len(changed) == 0 {
			resp.Diagnostics.AddError(fmt.Sprintf("%s %q kept changing in Featureflip during the update", resourceType, key),
				"Its version moved again between the re-read and the retry, but nothing Terraform manages changed: only "+
					"values Featureflip maintains itself, such as a webhook's delivery failure count or a flag trigger "+
					"firing. Nothing was written to it. Run terraform apply again.")
		}
	}
	if ok && len(changed) > 0 {
		resp.Diagnostics.AddError(conflictSummary(resourceType, key),
			fmt.Sprintf("Changed: %s.\n\n%s", strings.Join(changed, ", "), conflictDetail))
	}
	keepPriorState(req, resp)
	return false, nil
}

// recheck re-reads the object after a 412 and returns the attributes in
// conflict and the new ETag. ok is false when the re-read failed, which is
// then in the diagnostics.
func recheck[E any](ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse, resourceType, key string,
	reread func() (any, E, error),
) (changed []string, etag E, ok bool) {
	current, etag, err := reread()
	if err != nil {
		if err != errReported {
			resp.Diagnostics.AddError(fmt.Sprintf("Re-reading %s %q after it changed in Featureflip failed", resourceType, key), err.Error())
		}
		return nil, etag, false
	}
	changed, d := conflicts(ctx, req.State, req.Plan, current)
	resp.Diagnostics.Append(d...)
	return changed, etag, !d.HasError()
}

// conflicts lists, sorted, the top-level attributes whose re-read value
// (current, mapped as Read maps it with prior as the prior state) differs both
// from prior, the state the plan was made from, and from the planned value.
//
// Every attribute counts, not only the ones the update writes: a retry must
// not overwrite a change to any argument Terraform manages, and an attribute
// planned as a known value must still hold it after the apply, or Terraform
// reports an inconsistent result. But a value that already is the planned one
// loses nothing when it is written again: an earlier attempt of this update
// that landed (a 503 from the gateway, then 412 on the resend), a partial
// multi-step apply rerun with -refresh=false, a ramp aborted to the very
// rollout the configuration sets. A value the plan leaves unknown matches
// anything: Terraform expects no particular value there.
func conflicts(ctx context.Context, prior tfsdk.State, plan tfsdk.Plan, current any) ([]string, diag.Diagnostics) {
	cur := tfsdk.State{Schema: prior.Schema, Raw: tftypes.NewValue(prior.Schema.Type().TerraformType(ctx), nil)}
	diags := cur.Set(ctx, current)
	if diags.HasError() {
		return nil, diags
	}
	var priorVals, curVals, planVals map[string]tftypes.Value
	for _, v := range []struct {
		raw tftypes.Value
		dst *map[string]tftypes.Value
	}{{prior.Raw, &priorVals}, {cur.Raw, &curVals}, {plan.Raw, &planVals}} {
		if v.raw.IsNull() || !v.raw.IsKnown() {
			continue
		}
		if err := v.raw.As(v.dst); err != nil {
			diags.AddError("Comparing state after a conflicting change failed", err.Error())
			return nil, diags
		}
	}

	var changed []string
	for name := range prior.Schema.GetAttributes() {
		pv, planned := planVals[name]
		if !priorVals[name].Equal(curVals[name]) && (!planned || !matchesPlan(pv, curVals[name])) {
			changed = append(changed, name)
		}
	}
	sort.Strings(changed)
	return changed, diags
}

// matchesPlan reports whether v is a value the plan allows: equal to it, an
// unknown part of the plan matching anything.
func matchesPlan(plan, v tftypes.Value) bool {
	if !plan.IsKnown() {
		return true
	}
	if plan.IsFullyKnown() {
		return plan.Equal(v)
	}
	// Partly unknown, so plan is a known, non-null collection or object.
	if v.IsNull() || !v.IsKnown() {
		return false
	}
	switch plan.Type().(type) {
	case tftypes.List, tftypes.Tuple:
		var p, c []tftypes.Value
		if plan.As(&p) != nil || v.As(&c) != nil || len(p) != len(c) {
			return false
		}
		for i := range p {
			if !matchesPlan(p[i], c[i]) {
				return false
			}
		}
		return true
	case tftypes.Set:
		var p, c []tftypes.Value
		if plan.As(&p) != nil || v.As(&c) != nil || len(p) != len(c) {
			return false
		}
		used := make([]bool, len(c))
	next:
		for _, pe := range p {
			for j, ce := range c {
				if !used[j] && matchesPlan(pe, ce) {
					used[j] = true
					continue next
				}
			}
			return false
		}
		return true
	case tftypes.Map, tftypes.Object:
		var p, c map[string]tftypes.Value
		if plan.As(&p) != nil || v.As(&c) != nil || len(p) != len(c) {
			return false
		}
		for k, pe := range p {
			ce, ok := c[k]
			if !ok || !matchesPlan(pe, ce) {
				return false
			}
		}
		return true
	}
	return false
}
