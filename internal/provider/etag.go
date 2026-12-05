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
// The ETag covers the whole object, including what Terraform doesn't manage (a
// webhook's failure count, a trigger's last firing, a webhook's secrets, an
// attribute the config leaves out). So a 412 is only a conflict if something
// Terraform manages changed: Update then re-reads the object, maps it as Read
// would, and compares the managed attributes with the state the plan was made
// from (unchangedSinceRead). Equal means the change was to something else, and
// the write is retried once with the new ETag. A second 412 is reported as is.
//
// Only the PUTs of the flag, flag-environment, environment, segment, webhook
// and flag-trigger resources accept If-Match, and the change-freeze PATCH
// (featureflip_change_freeze keeps its ETag under the same key and runs its own
// re-check); the API refuses it (400) on every other write, so it is never
// sent there. Private state with no ETag (state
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

// errReported stands for a failure already added to the diagnostics.
var errReported = errors.New("reported in diagnostics")

const conflictDetail = "It was changed in Featureflip (the dashboard, the API or another tool) after the refresh this plan was made from, " +
	"so applying the plan would have overwritten that change. Nothing was written to it. Run terraform plan " +
	"again to see the change, then apply."

func conflictSummary(resourceType, key string) string {
	return fmt.Sprintf("%s %q changed in Featureflip since Terraform last read it", resourceType, key)
}

// addWriteError reports a failed write under summary, unless it is a 412 (one
// left after the re-check and retry): the object changed in Featureflip since
// Terraform last read it, which gets its own diagnostic naming the resource
// type and key.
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
// new ETag. If nothing Terraform manages changed (unchangedSinceRead), write
// runs once more with the new ETag and its error is returned. If something
// did, the conflict diagnostic is added and proceed is false. etag is generic
// because flag_environment keeps two.
//
// A 412 always comes before anything is written, so when the result is a
// conflict (proceed false, or the retry refused too) the prior state is kept.
func writeIfUnchanged[E any](ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse, resourceType, key string, etag E,
	write func(ifMatch E) error, reread func() (current any, etag E, err error),
) (proceed bool, err error) {
	err = write(etag)
	if !client.IsPreconditionFailed(err) {
		return true, err
	}
	current, newETag, rerr := reread()
	if rerr != nil {
		if rerr != errReported {
			resp.Diagnostics.AddError(fmt.Sprintf("Re-reading %s %q after it changed in Featureflip failed", resourceType, key), rerr.Error())
		}
		keepPriorState(req, resp)
		return false, nil
	}
	if !unchangedSinceRead(ctx, req, resourceType, key, current, &resp.Diagnostics) {
		keepPriorState(req, resp)
		return false, nil
	}
	err = write(newETag)
	if client.IsPreconditionFailed(err) {
		keepPriorState(req, resp)
	}
	return true, err
}

// unchangedSinceRead decides what a 412 means. current is the object re-read
// after it, mapped as Read maps it with req.State as the prior state. It
// reports true when nothing Terraform manages differs from req.State, the
// state the plan was made from: the change was to something else (a webhook's
// delivery failures or signing secrets, a trigger's last firing), and the
// caller retries once with the new ETag. Otherwise it adds the conflict
// diagnostic, naming the attributes that changed.
func unchangedSinceRead(ctx context.Context, req resource.UpdateRequest, resourceType, key string, current any, diags *diag.Diagnostics) bool {
	changed, d := managedChanges(ctx, req.State, req.Plan, req.Config, current)
	diags.Append(d...)
	if diags.HasError() {
		return false
	}
	if len(changed) > 0 {
		diags.AddError(conflictSummary(resourceType, key),
			fmt.Sprintf("Changed: %s.\n\n%s", strings.Join(changed, ", "), conflictDetail))
		return false
	}
	tflog.Info(ctx, "If-Match failed on a change to attributes Terraform does not manage; retrying with the new ETag",
		map[string]any{"resource_type": resourceType, "key": key})
	return true
}

// managedChanges lists, sorted, the top-level attributes whose value in
// current differs from prior. Every attribute counts, not only the ones the
// update writes: a retry must not overwrite a change to any argument
// Terraform manages, and an attribute planned as a known value (one carried
// over from state included) must still hold it after the apply, or Terraform
// reports an inconsistent result. Only an attribute that is unknown in the
// plan and not set in the config is skipped: Terraform neither sets it nor
// expects a value for it.
func managedChanges(ctx context.Context, prior tfsdk.State, plan tfsdk.Plan, config tfsdk.Config, current any) ([]string, diag.Diagnostics) {
	cur := tfsdk.State{Schema: prior.Schema, Raw: tftypes.NewValue(prior.Schema.Type().TerraformType(ctx), nil)}
	diags := cur.Set(ctx, current)
	if diags.HasError() {
		return nil, diags
	}
	var priorVals, curVals, planVals, configVals map[string]tftypes.Value
	for _, v := range []struct {
		raw tftypes.Value
		dst *map[string]tftypes.Value
	}{{prior.Raw, &priorVals}, {cur.Raw, &curVals}, {plan.Raw, &planVals}, {config.Raw, &configVals}} {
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
		cv, configured := configVals[name]
		if (!planned || !pv.IsFullyKnown()) && (!configured || cv.IsNull()) {
			continue
		}
		if !priorVals[name].Equal(curVals[name]) {
			changed = append(changed, name)
		}
	}
	sort.Strings(changed)
	return changed, diags
}
