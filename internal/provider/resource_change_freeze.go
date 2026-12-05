package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

type changeFreezeResource struct{ resourceWithClient }

var (
	_ resource.Resource                   = (*changeFreezeResource)(nil)
	_ resource.ResourceWithConfigure      = (*changeFreezeResource)(nil)
	_ resource.ResourceWithImportState    = (*changeFreezeResource)(nil)
	_ resource.ResourceWithValidateConfig = (*changeFreezeResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*changeFreezeResource)(nil)
)

func newChangeFreezeResource() resource.Resource { return &changeFreezeResource{} }

// Limits the API enforces on a window.
const (
	maxFreezeNameLength   = 200
	maxFreezeReasonLength = 1000
	maxFreezeEnvironments = 50
)

// freezeETagKey is the private-state key holding the ETag of the last read,
// sent as If-Match on the next PATCH.
const freezeETagKey = "etag"

// freezeClock is the time ModifyPlan judges "has this window ended?" against;
// tests replace it.
var freezeClock = time.Now

var environmentKeyPattern = regexp.MustCompile(`^[a-z0-9-]+$`)

// trimmedLength checks a name or reason the way the API does: trimmed, then
// counted in UTF-16 code units (.NET's string.Length), 1 to max. Padding is
// accepted; the API trims it and Read keeps the configured spelling.
type trimmedLength struct{ max int }

func (v trimmedLength) Description(context.Context) string {
	return fmt.Sprintf("must not be blank, and at most %d characters once trimmed", v.max)
}

func (v trimmedLength) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (v trimmedLength) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	n := len(utf16.Encode([]rune(strings.TrimSpace(req.ConfigValue.ValueString()))))
	switch {
	case n == 0:
		resp.Diagnostics.AddAttributeError(req.Path, "Must not be blank", "The value is empty or only whitespace.")
	case n > v.max:
		resp.Diagnostics.AddAttributeError(req.Path, "Too long",
			fmt.Sprintf("The value is %d characters (UTF-16 code units) once trimmed; the API allows at most %d.", n, v.max))
	}
}

type changeFreezeModel struct {
	ID                    types.String `tfsdk:"id"`
	Name                  types.String `tfsdk:"name"`
	Reason                types.String `tfsdk:"reason"`
	Project               types.String `tfsdk:"project"`
	AllEnvironments       types.Bool   `tfsdk:"all_environments"`
	EnvironmentKeys       types.Set    `tfsdk:"environment_keys"`
	StartsAt              types.String `tfsdk:"starts_at"`
	EndsAt                types.String `tfsdk:"ends_at"`
	ScheduledChangePolicy types.String `tfsdk:"scheduled_change_policy"`
	Status                types.String `tfsdk:"status"`
	Enforcing             types.Bool   `tfsdk:"enforcing"`
	EndedAt               types.String `tfsdk:"ended_at"`
}

func (r *changeFreezeResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_change_freeze"
}

// openEndedReplace replaces the window when ends_at is removed: the API keeps
// an omitted end as it was, and only a window created to start now may be
// open-ended, so the honest model is a new freeze-now window.
func openEndedReplace() planmodifier.String {
	return stringplanmodifier.RequiresReplaceIf(
		func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
			resp.RequiresReplace = !req.StateValue.IsNull() && req.ConfigValue.IsNull()
		},
		"Removing ends_at ends this window and starts a new open-ended one now.",
		"Removing `ends_at` ends this window and starts a new open-ended one now.",
	)
}

func (r *changeFreezeResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A change freeze: a window during which flag changes in the environments it covers are refused " +
			"(`422 change_frozen`) and scheduled changes due inside it are held or failed. Creating one needs an Admin " +
			"token that is not restricted to projects, and the Business plan or above.\n\n" +
			"Omit `starts_at` to freeze now; `ends_at` may then be omitted too, for a freeze that lasts until it is " +
			"destroyed. A scheduled window needs both. Times are RFC 3339; any offset is accepted and compared as an " +
			"instant, so `2026-12-24T19:00:00+01:00` and the API's `2026-12-24T18:00:00Z` are not a diff.\n\n" +
			"Lifecycle: a window that has not started can be edited freely. Once it is active its start cannot move " +
			"(the API's 400 is reported as is; `terraform apply -replace` ends it and creates a new one) and it cannot " +
			"be ended by moving `ends_at` into the past: destroy it instead. A window that has ended is history and " +
			"cannot be edited, so changing any argument of an ended window replaces it with a new one, which lets one " +
			"resource be re-pointed at the next release weekend. `status`, `enforcing` and `ended_at` follow the clock " +
			"and never cause a diff, so a window that ends by itself stays in state quietly.\n\n" +
			"Destroying it deletes a window that has not started, ends an active one now, and drops an ended one from " +
			"state, where the API keeps it as history.\n\n" +
			"Changing `project` to another project replaces the window; naming the same project by id instead of key, " +
			"or the other way round, does not. A replacement needs a `starts_at` in the future (or none, to freeze " +
			"now): one that has passed is refused at plan time, before the current window is touched.\n\n" +
			"While change freezes are switched off for the organization the API hides every window, so a refresh " +
			"drops them from state although they keep enforcing; destroying one still ends or deletes it.\n\n" +
			"Import with the window's id.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				Description:   "The change freeze id.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				Required:    true,
				Description: fmt.Sprintf("Display name, up to %d characters.", maxFreezeNameLength),
				Validators:  []validator.String{trimmedLength{max: maxFreezeNameLength}},
			},
			"reason": schema.StringAttribute{
				Required:    true,
				Description: fmt.Sprintf("Why the freeze is in place, shown to anyone whose change it refuses. Up to %d characters.", maxFreezeReasonLength),
				Validators:  []validator.String{trimmedLength{max: maxFreezeReasonLength}},
			},
			"project": schema.StringAttribute{
				Optional: true,
				Description: "Project key or id for a project window. Omit for an organization-wide window, whose " +
					"`environment_keys` match environments with those keys in every project. Changing it to another project " +
					"replaces the window; switching between the same project's key and id does not.",
				Validators: []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"all_environments": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
				Description: "Cover every environment (of the project, or of the organization for an organization-wide " +
					"window). Set this or `environment_keys`, not both.",
			},
			"environment_keys": schema.SetAttribute{
				ElementType: types.StringType,
				Optional:    true,
				Description: fmt.Sprintf("Keys of the environments to freeze, 1 to %d. A project window resolves them within "+
					"the project, and each must exist there; an organization-wide window matches every environment with "+
					"that key, now or later. Set this or `all_environments = true`.", maxFreezeEnvironments),
				Validators: []validator.Set{
					setvalidator.SizeBetween(1, maxFreezeEnvironments),
					setvalidator.ValueStringsAre(
						stringvalidator.LengthBetween(1, 100),
						stringvalidator.RegexMatches(environmentKeyPattern, "must contain only lowercase letters, numbers and hyphens"),
					),
				},
			},
			"starts_at": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "When the freeze starts (RFC 3339, with an offset). Must be in the future when the window " +
					"is created or rescheduled. Omit to freeze now; the start the API records is then read back. Removing " +
					"it later keeps the window's start.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
				Validators:    []validator.String{rfc3339Validator{}},
			},
			"ends_at": schema.StringAttribute{
				Optional: true,
				Description: "When the freeze ends (RFC 3339, with an offset), after `starts_at`. Required with " +
					"`starts_at`. Omit, together with `starts_at`, for an open-ended freeze that lasts until it is " +
					"destroyed. Removing it from a window that has one ends that window and starts a new open-ended one.",
				PlanModifiers: []planmodifier.String{openEndedReplace()},
				Validators:    []validator.String{rfc3339Validator{}},
			},
			"scheduled_change_policy": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Default:  stringdefault.StaticString("Hold"),
				Description: "What happens to a scheduled flag change that comes due inside the window: `Hold` (the " +
					"default) applies it once the window ends, `Fail` fails it.",
				Validators: []validator.String{stringvalidator.OneOf("Hold", "Fail")},
			},
			"status": schema.StringAttribute{
				Computed:    true,
				Description: "`Upcoming`, `Active` or `Ended`, by the clock at the last refresh.",
			},
			"enforcing": schema.BoolAttribute{
				Computed: true,
				Description: "Whether the window is active and actually refusing changes. An active window does not " +
					"enforce when the organization's plan no longer includes change freezes and it had not started enforcing before.",
			},
			"ended_at": schema.StringAttribute{
				Computed:    true,
				Description: "When the window was ended early (RFC 3339, UTC), for example from the app. Null while it runs, and for a window that ran to `ends_at`.",
			},
		},
	}
}

func (r *changeFreezeResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg changeFreezeModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !cfg.AllEnvironments.IsUnknown() && !cfg.EnvironmentKeys.IsUnknown() {
		all := cfg.AllEnvironments.ValueBool()
		keys := !cfg.EnvironmentKeys.IsNull()
		switch {
		case all && keys:
			resp.Diagnostics.AddAttributeError(path.Root("environment_keys"), "Set environment_keys or all_environments, not both",
				"A freeze that covers every environment cannot also list environments.")
		case !all && !keys:
			resp.Diagnostics.AddAttributeError(path.Root("environment_keys"), "Choose the environments to freeze",
				"Set environment_keys, or all_environments = true to freeze every environment.")
		}
	}
	if cfg.StartsAt.IsUnknown() || cfg.EndsAt.IsUnknown() {
		return
	}
	if !cfg.StartsAt.IsNull() && cfg.EndsAt.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("ends_at"), "A scheduled freeze needs ends_at",
			"Only a freeze that starts now may be open-ended: set ends_at, or omit starts_at to freeze now.")
		return
	}
	if cfg.StartsAt.IsNull() || cfg.EndsAt.IsNull() {
		return
	}
	start, errS := parseExpiry(cfg.StartsAt.ValueString())
	end, errE := parseExpiry(cfg.EndsAt.ValueString())
	if errS == nil && errE == nil && !end.After(start) {
		resp.Diagnostics.AddAttributeError(path.Root("ends_at"), "ends_at must be after starts_at",
			fmt.Sprintf("The freeze would end (%s) before it starts (%s).", cfg.EndsAt.ValueString(), cfg.StartsAt.ValueString()))
	}
}

// freezeHasEnded reports whether the window in state can no longer be edited:
// the last read said so, it was ended early, or its end has passed since.
func freezeHasEnded(m changeFreezeModel, now time.Time) bool {
	if m.Status.ValueString() == client.FreezeEnded || (!m.EndedAt.IsNull() && !m.EndedAt.IsUnknown()) {
		return true
	}
	if m.EndsAt.IsNull() || m.EndsAt.IsUnknown() {
		return false
	}
	end, err := parseExpiry(m.EndsAt.ValueString())
	return err == nil && !now.Before(end)
}

// ModifyPlan decides replacement:
//   - `project` naming another project replaces the window; the same project
//     by id instead of key (the API answers with the key) does not.
//   - A window that has ended is replaced when any argument changes: the API
//     refuses every edit to an ended window, which is history, and a new window
//     is what the changed config describes. Unknown values are not judged; if
//     one turns out to differ, the PATCH reports the API's refusal.
//
// A replacement whose configured starts_at has passed is refused here: the
// create would be refused too, after destroy had already ended the window.
func (r *changeFreezeResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var plan, state, cfg changeFreezeModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	other, err := r.otherProject(ctx, plan.Project, state.Project)
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("project"), "Resolving the change freeze's project failed", err.Error())
		return
	}
	if other {
		resp.RequiresReplace = resp.RequiresReplace.Append(path.Root("project"))
	}
	now := freezeClock()
	if freezeHasEnded(state, now) {
		for _, p := range freezeChangedPaths(plan, state) {
			resp.RequiresReplace = resp.RequiresReplace.Append(p)
		}
	}
	if len(resp.RequiresReplace) == 0 || cfg.StartsAt.IsNull() || cfg.StartsAt.IsUnknown() {
		return
	}
	if start, err := parseExpiry(cfg.StartsAt.ValueString()); err == nil && !start.After(now) {
		resp.Diagnostics.AddAttributeError(path.Root("starts_at"), "The replacement window would start in the past",
			fmt.Sprintf("This change replaces the change freeze, and the new window's starts_at (%s) has passed, which "+
				"the API refuses. Move starts_at into the future, or omit it to freeze now.", cfg.StartsAt.ValueString()))
	}
}

// otherProject reports whether the planned project is a different project from
// the one in state. The same project spelled by key in one and by id in the
// other is not: the API resolves both. An unknown plan is assumed to differ, as
// RequiresReplace would.
func (r *changeFreezeResource) otherProject(ctx context.Context, plan, state types.String) (bool, error) {
	switch {
	case plan.IsUnknown():
		return true, nil
	case plan.Equal(state):
		return false, nil
	case plan.IsNull() || state.IsNull():
		return true, nil
	case r.client == nil:
		// Can't resolve: don't default to the destructive answer.
		return false, nil
	}
	p, err := r.client.GetProject(ctx, plan.ValueString())
	if client.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !namesProject(p, state.ValueString()), nil
}

// projectMoved checks, before Update writes anything, that a respelled
// project still names the window's project. ModifyPlan decides that when it
// can, but with the provider configuration unknown at plan time it has no
// client and plans an update; the PATCH can't move a window, so applying it
// would record a project the window isn't in. It returns why the update must
// stop, or "" to proceed.
func (r *changeFreezeResource) projectMoved(ctx context.Context, plan, state types.String) string {
	if plan.IsNull() || plan.IsUnknown() || state.IsNull() || plan.Equal(state) {
		return ""
	}
	p, err := r.client.GetProject(ctx, plan.ValueString())
	switch {
	case client.IsNotFound(err):
	case err != nil:
		return fmt.Sprintf("Checking that project %q is the window's project (%q) failed, so nothing was changed: %s",
			plan.ValueString(), state.ValueString(), err)
	case namesProject(p, state.ValueString()):
		return ""
	}
	return fmt.Sprintf("project changed from %q to %q, which is another project. A window can't move between "+
		"projects: it must be replaced, which this plan did not show (the provider configuration was not known when "+
		"it was planned). Nothing was changed; run terraform plan again to see the replacement.",
		state.ValueString(), plan.ValueString())
}

// namesProject reports whether ref is p's key or id.
func namesProject(p *client.Project, ref string) bool {
	return ref == p.Key || strings.EqualFold(ref, p.ID)
}

// freezeChangedPaths lists the arguments whose known planned value differs
// from state; times and environment keys are compared as the API stores them.
func freezeChangedPaths(plan, state changeFreezeModel) []path.Path {
	var changed []path.Path
	differs := func(p, s attr.Value) bool { return !p.IsUnknown() && !p.Equal(s) }
	// The API trims names and reasons, so padding alone is no change.
	trimmedDiffers := func(p, s types.String) bool {
		return !p.IsUnknown() && strings.TrimSpace(p.ValueString()) != strings.TrimSpace(s.ValueString())
	}
	if trimmedDiffers(plan.Name, state.Name) {
		changed = append(changed, path.Root("name"))
	}
	if trimmedDiffers(plan.Reason, state.Reason) {
		changed = append(changed, path.Root("reason"))
	}
	if differs(plan.AllEnvironments, state.AllEnvironments) {
		changed = append(changed, path.Root("all_environments"))
	}
	if !plan.EnvironmentKeys.IsUnknown() && !sameKeys(plan.EnvironmentKeys, state.EnvironmentKeys) {
		changed = append(changed, path.Root("environment_keys"))
	}
	if !plan.StartsAt.IsUnknown() && expiryChanged(plan.StartsAt, state.StartsAt) {
		changed = append(changed, path.Root("starts_at"))
	}
	if !plan.EndsAt.IsUnknown() && expiryChanged(plan.EndsAt, state.EndsAt) {
		changed = append(changed, path.Root("ends_at"))
	}
	if differs(plan.ScheduledChangePolicy, state.ScheduledChangePolicy) {
		changed = append(changed, path.Root("scheduled_change_policy"))
	}
	return changed
}

// setStrings returns a known set's elements, sorted; nil for null, unknown,
// or a set holding an unknown element.
func setStrings(s types.Set) []string {
	if s.IsNull() || s.IsUnknown() {
		return nil
	}
	out := make([]string, 0, len(s.Elements()))
	for _, e := range s.Elements() {
		v, ok := e.(types.String)
		if !ok || v.IsUnknown() || v.IsNull() {
			return nil
		}
		out = append(out, v.ValueString())
	}
	slices.Sort(out)
	return out
}

// normalizeKeys is the key list as the API stores it: trimmed, lower-cased,
// without duplicates, sorted.
func normalizeKeys(keys []string) []string {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, strings.ToLower(strings.TrimSpace(k)))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func sameKeys(a, b types.Set) bool {
	if a.IsNull() || b.IsNull() {
		return a.IsNull() == b.IsNull()
	}
	return slices.Equal(normalizeKeys(setStrings(a)), normalizeKeys(setStrings(b)))
}

// keysToModel turns the API's environment keys into state, keeping prior's
// spelling when it names the same set. No keys (an all-environments window, or
// a project window whose environments were all deleted) is null.
func keysToModel(prior types.Set, f *client.ChangeFreeze) types.Set {
	if f.AllEnvironments || len(f.EnvironmentKeys) == 0 {
		return types.SetNull(types.StringType)
	}
	if !prior.IsNull() && !prior.IsUnknown() && slices.Equal(normalizeKeys(setStrings(prior)), normalizeKeys(f.EnvironmentKeys)) {
		return prior
	}
	elems := make([]attr.Value, len(f.EnvironmentKeys))
	for i, k := range f.EnvironmentKeys {
		elems[i] = types.StringValue(k)
	}
	return types.SetValueMust(types.StringType, elems)
}

// trimmedToModel keeps prior when the API's value is just prior trimmed (it
// trims names and reasons), so surrounding whitespace is not a diff.
func trimmedToModel(prior types.String, server string) types.String {
	if !prior.IsNull() && !prior.IsUnknown() && strings.TrimSpace(prior.ValueString()) == server {
		return prior
	}
	return types.StringValue(server)
}

// projectToState is the project for state: the API answers with the key, so
// prior is kept when it is that key, or the id of that same project (checked
// against the projects API; a wrong id gives way to the key).
func (r *changeFreezeResource) projectToState(ctx context.Context, prior types.String, server *string) (types.String, error) {
	if server == nil {
		return types.StringNull(), nil
	}
	if prior.IsNull() || prior.IsUnknown() || uuid.Validate(prior.ValueString()) != nil {
		return types.StringValue(*server), nil
	}
	p, err := r.client.GetProject(ctx, prior.ValueString())
	if client.IsNotFound(err) {
		return types.StringValue(*server), nil
	}
	if err != nil {
		return types.StringNull(), fmt.Errorf("resolving project %q: %w", prior.ValueString(), err)
	}
	if p.Key == *server {
		return prior, nil
	}
	return types.StringValue(*server), nil
}

// applyFreeze copies what the API reports into m, keeping m's spelling of any
// value the API stores in another form. It leaves project alone: Create and
// Update keep the planned project (the API resolved exactly that reference,
// and ModifyPlan checked it names the window's project), and Read resolves it
// with projectToState.
func applyFreeze(m *changeFreezeModel, f *client.ChangeFreeze) {
	m.ID = types.StringValue(f.ID)
	m.Name = trimmedToModel(m.Name, f.Name)
	m.Reason = trimmedToModel(m.Reason, f.Reason)
	m.AllEnvironments = types.BoolValue(f.AllEnvironments)
	m.EnvironmentKeys = keysToModel(m.EnvironmentKeys, f)
	m.StartsAt = expiryToModel(m.StartsAt, &f.StartsAt)
	m.EndsAt = expiryToModel(m.EndsAt, f.EndsAt)
	m.ScheduledChangePolicy = types.StringValue(f.ScheduledChangePolicy)
	m.Status = types.StringValue(f.Status)
	m.Enforcing = types.BoolValue(f.Enforcing)
	m.EndedAt = types.StringPointerValue(f.EndedAt)
}

func encodeETag(etag string) []byte {
	b, _ := json.Marshal(etag)
	return b
}

func decodeETag(raw []byte) string {
	var etag string
	if len(raw) == 0 || json.Unmarshal(raw, &etag) != nil {
		return ""
	}
	return etag
}

func timeWire(v types.String) (*string, error) {
	if v.IsNull() || v.IsUnknown() {
		return nil, nil
	}
	s, err := expiryWireValue(v)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func (r *changeFreezeResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan changeFreezeModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	in := client.CreateChangeFreezeRequest{
		Name:                  plan.Name.ValueString(),
		Reason:                plan.Reason.ValueString(),
		Project:               plan.Project.ValueStringPointer(),
		AllEnvironments:       plan.AllEnvironments.ValueBoolPointer(),
		EnvironmentKeys:       setStrings(plan.EnvironmentKeys),
		ScheduledChangePolicy: plan.ScheduledChangePolicy.ValueStringPointer(),
	}
	var err error
	if in.StartsAt, err = timeWire(plan.StartsAt); err == nil {
		in.EndsAt, err = timeWire(plan.EndsAt)
	}
	if err != nil {
		resp.Diagnostics.AddError("Invalid featureflip_change_freeze time", err.Error())
		return
	}
	f, err := r.client.CreateChangeFreeze(ctx, in)
	if err != nil {
		resp.Diagnostics.AddError(fmt.Sprintf("Creating featureflip_change_freeze %q failed", plan.Name.ValueString()), err.Error()+freezeGateHint(err))
		return
	}
	// The create response is the whole window. Its ETag comes with the next
	// read, which every plan makes before an update. Nothing else is called
	// once the window exists: a failure now would taint a live freeze, and the
	// next apply would end it to replace it.
	applyFreeze(&plan, f)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

// freezeGateHint explains the refusals a correct create can still get.
func freezeGateHint(err error) string {
	switch {
	case client.HasCode(err, "PLAN_FEATURE_UNAVAILABLE"):
		return "\n\nChange freezes need the Business plan or above."
	case client.IsNotFound(err):
		return "\n\nIf the project exists, change freezes may not be enabled for this organization yet."
	}
	var ae *client.APIError
	if errors.As(err, &ae) && ae.StatusCode == http.StatusForbidden {
		return "\n\nManaging change freezes needs an Admin token that is not restricted to specific projects."
	}
	return ""
}

func (r *changeFreezeResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state changeFreezeModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	f, etag, err := r.client.GetChangeFreeze(ctx, state.ID.ValueString())
	if client.IsNotFound(err) {
		// Deleted, or hidden: with change freezes switched off for the
		// organization every read 404s while the window still enforces. The
		// two can't be told apart, so either drops it from state (see the
		// resource description); Delete does not trust this 404.
		resp.State.RemoveResource(ctx)
		return
	}
	if err == nil {
		state.Project, err = r.projectToState(ctx, state.Project, f.Project)
	}
	if err != nil {
		resp.Diagnostics.AddError(fmt.Sprintf("Reading featureflip_change_freeze %q failed", state.ID.ValueString()), err.Error())
		return
	}
	applyFreeze(&state, f)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
	if etag != "" {
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, freezeETagKey, encodeETag(etag))...)
	}
}

// freezePatch is the PATCH for what changed between state and plan; a field
// the API already holds is left out, so an active window's start is never
// re-sent and an unchanged window gets no write at all.
func freezePatch(plan, state changeFreezeModel) (client.UpdateChangeFreezeRequest, error) {
	var in client.UpdateChangeFreezeRequest
	if !plan.Name.Equal(state.Name) {
		in.Name = plan.Name.ValueStringPointer()
	}
	if !plan.Reason.Equal(state.Reason) {
		in.Reason = plan.Reason.ValueStringPointer()
	}
	if !plan.AllEnvironments.Equal(state.AllEnvironments) || !sameKeys(plan.EnvironmentKeys, state.EnvironmentKeys) {
		in.AllEnvironments = plan.AllEnvironments.ValueBoolPointer()
		if !plan.AllEnvironments.ValueBool() {
			in.EnvironmentKeys = setStrings(plan.EnvironmentKeys)
		}
	}
	var err error
	if !plan.StartsAt.IsUnknown() && !plan.StartsAt.IsNull() && expiryChanged(plan.StartsAt, state.StartsAt) {
		if in.StartsAt, err = timeWire(plan.StartsAt); err != nil {
			return in, err
		}
	}
	// A removed ends_at replaces the window (openEndedReplace): the PATCH can't clear it.
	if !plan.EndsAt.IsNull() && expiryChanged(plan.EndsAt, state.EndsAt) {
		if in.EndsAt, err = timeWire(plan.EndsAt); err != nil {
			return in, err
		}
	}
	if !plan.ScheduledChangePolicy.Equal(state.ScheduledChangePolicy) {
		in.ScheduledChangePolicy = plan.ScheduledChangePolicy.ValueStringPointer()
	}
	return in, nil
}

func (r *changeFreezeResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state changeFreezeModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	plan.ID = state.ID
	if msg := r.projectMoved(ctx, plan.Project, state.Project); msg != "" {
		// Nothing is written: keep the prior state, not the plan.
		resp.Diagnostics.AddAttributeError(path.Root("project"), "Change freeze project changed", msg)
		resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
		return
	}
	if plan.EndsAt.IsNull() && !state.EndsAt.IsNull() {
		// ends_at was unknown when planned and turned out null. Clearing it
		// needs a new window, which only a plan that knows the value can make.
		resp.Diagnostics.AddAttributeError(path.Root("ends_at"), "ends_at became null during apply",
			"ends_at was unknown when this change was planned and resolved to null. Removing ends_at replaces the "+
				"window (an open-ended window can only start now), which the plan did not show. Run terraform apply "+
				"again to see and confirm the replacement.")
		// Nothing was written: keep the prior state, not the plan.
		resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
		return
	}
	in, err := freezePatch(plan, state)
	if err != nil {
		resp.Diagnostics.AddError("Invalid featureflip_change_freeze time", err.Error())
		return
	}

	var f *client.ChangeFreeze
	var etag string
	if in.Empty() {
		// Only a spelling changed (an offset, whitespace): nothing to write.
		f, etag, err = r.client.GetChangeFreeze(ctx, id)
	} else {
		raw, d := req.Private.GetKey(ctx, freezeETagKey)
		resp.Diagnostics.Append(d...)
		f, etag, err = r.client.UpdateChangeFreeze(ctx, id, decodeETag(raw), in)
		if isPreconditionFailed(err) {
			var changed []string
			f, etag, changed, err = r.retryStale(ctx, id, in, state)
			if len(changed) > 0 {
				resp.Diagnostics.AddError(fmt.Sprintf("Updating featureflip_change_freeze %q refused", id),
					fmt.Sprintf("%s changed outside Terraform since the last refresh, so this update would overwrite "+
						"that change. Run terraform plan to see the window as it is now, then apply again.",
						strings.Join(changed, ", ")))
				return
			}
		}
	}
	if err != nil {
		resp.Diagnostics.AddError(fmt.Sprintf("Updating featureflip_change_freeze %q failed", id), err.Error()+freezeUpdateHint(err, in, state))
		return
	}
	applyFreeze(&plan, f)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
	if etag != "" {
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, freezeETagKey, encodeETag(etag))...)
	}
}

func isPreconditionFailed(err error) bool {
	var ae *client.APIError
	return errors.As(err, &ae) && ae.StatusCode == http.StatusPreconditionFailed
}

// retryStale handles a 412 on the PATCH. The ETag covers the whole response,
// so it also moves when the window starts or ends, or an approval is granted,
// none of which is an argument. It re-reads the window: if every argument
// still holds its state value, only those moved, and the PATCH is resent once
// with the new ETag. Otherwise it returns the arguments that changed and
// writes nothing: that is the concurrent edit If-Match exists to catch, and
// any of them would also come back in the response unplanned.
func (r *changeFreezeResource) retryStale(ctx context.Context, id string, in client.UpdateChangeFreezeRequest, state changeFreezeModel) (*client.ChangeFreeze, string, []string, error) {
	cur, etag, err := r.client.GetChangeFreeze(ctx, id)
	if err != nil {
		return nil, "", nil, err
	}
	if changed := argumentsChanged(state, cur); len(changed) > 0 {
		return nil, "", changed, nil
	}
	f, newETag, err := r.client.UpdateChangeFreeze(ctx, id, etag, in)
	return f, newETag, nil, err
}

// argumentsChanged lists the arguments whose current API value is no longer
// the one in state, compared the way Read normalises them. A window never
// changes project, so project is only checked for appearing or vanishing.
func argumentsChanged(state changeFreezeModel, cur *client.ChangeFreeze) []string {
	now := state
	applyFreeze(&now, cur)
	var changed []string
	for _, a := range []struct {
		name       string
		now, prior attr.Value
	}{
		{"name", now.Name, state.Name},
		{"reason", now.Reason, state.Reason},
		{"all_environments", now.AllEnvironments, state.AllEnvironments},
		{"environment_keys", now.EnvironmentKeys, state.EnvironmentKeys},
		{"starts_at", now.StartsAt, state.StartsAt},
		{"ends_at", now.EndsAt, state.EndsAt},
		{"scheduled_change_policy", now.ScheduledChangePolicy, state.ScheduledChangePolicy},
	} {
		if !a.now.Equal(a.prior) {
			changed = append(changed, a.name)
		}
	}
	if (cur.Project == nil) != state.Project.IsNull() {
		changed = append(changed, "project")
	}
	return changed
}

// freezeUpdateHint says what to do about a refused edit. The API's own message
// comes first, verbatim.
func freezeUpdateHint(err error, in client.UpdateChangeFreezeRequest, state changeFreezeModel) string {
	var ae *client.APIError
	if !errors.As(err, &ae) {
		return ""
	}
	switch {
	case ae.StatusCode == http.StatusPreconditionFailed:
		return "\n\nThe window changed again while it was being updated: its ETag also moves when it starts or ends " +
			"or a scheduled change is approved into it. Run terraform apply again."
	case ae.StatusCode == http.StatusBadRequest && in.StartsAt != nil &&
		(state.Status.ValueString() == client.FreezeActive || strings.Contains(ae.Message, "start of an active")):
		return "\n\nThe window is already active, so its start cannot move. To end it now and create a new window with " +
			"this start, run terraform apply -replace on this resource."
	case ae.StatusCode == http.StatusBadRequest && strings.Contains(ae.Message, "ended change freeze cannot be edited"):
		return "\n\nThe window has ended. Run terraform apply again: a refreshed plan replaces an ended window with a new one."
	}
	return freezeGateHint(err)
}

// Delete removes the window the only way its status allows: DELETE before it
// starts, POST …/end while it is active, and nothing once it has ended (the API
// keeps ended windows as history). The status can move on between the read and
// the write (a window starts, or ends by itself), which the API answers with a
// 400, so a refused write is retried from a fresh read.
//
// A 404 on the read is not proof the window is gone: with change freezes
// switched off for the organization, reads 404 while the window keeps
// enforcing, but end and delete still work. So it tries both blind.
func (r *changeFreezeResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state changeFreezeModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		var f *client.ChangeFreeze
		f, _, err = r.client.GetChangeFreeze(ctx, id)
		if client.IsNotFound(err) {
			if err = r.endOrDeleteBlind(ctx, id); err == nil {
				return
			}
			break
		}
		if err != nil {
			resp.Diagnostics.AddError(fmt.Sprintf("Reading featureflip_change_freeze %q before destroy failed", id), err.Error())
			return
		}
		switch f.Status {
		case client.FreezeEnded:
			return
		case client.FreezeUpcoming:
			err = r.client.DeleteChangeFreeze(ctx, id)
		case client.FreezeActive:
			_, err = r.client.EndChangeFreeze(ctx, id)
		default:
			resp.Diagnostics.AddError(fmt.Sprintf("Destroying featureflip_change_freeze %q failed", id),
				fmt.Sprintf("The API reported an unknown status %q.", f.Status))
			return
		}
		if err == nil || client.IsNotFound(err) {
			return
		}
		var ae *client.APIError
		if !errors.As(err, &ae) || ae.StatusCode != http.StatusBadRequest {
			break
		}
	}
	resp.Diagnostics.AddError(fmt.Sprintf("Destroying featureflip_change_freeze %q failed", id), err.Error()+freezeGateHint(err))
}

// endOrDeleteBlind ends the window, or deletes it if it has not started, when
// its status can't be read. A 404 from either means it is gone. End's 400 means
// not started (the delete handles it) or already ended; delete's 400 means
// ended, or started since the end was refused, so end gets one more try.
func (r *changeFreezeResource) endOrDeleteBlind(ctx context.Context, id string) error {
	_, err := r.client.EndChangeFreeze(ctx, id)
	if err == nil {
		return nil
	}
	if !client.IsNotFound(err) && !isBadRequest(err) {
		return err
	}
	err = r.client.DeleteChangeFreeze(ctx, id)
	if err == nil || client.IsNotFound(err) {
		return nil
	}
	if !isBadRequest(err) {
		return err
	}
	// 400: already ended, or it started between the end and the delete. End
	// it once more; a 404 or 400 now means there is nothing left to stop.
	if _, err = r.client.EndChangeFreeze(ctx, id); err == nil || client.IsNotFound(err) || isBadRequest(err) {
		return nil
	}
	return err
}

func isBadRequest(err error) bool {
	var ae *client.APIError
	return errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest
}

func (r *changeFreezeResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
