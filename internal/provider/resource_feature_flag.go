package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/listplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

type featureFlagResource struct{ resourceWithClient }

var (
	_ resource.Resource                   = (*featureFlagResource)(nil)
	_ resource.ResourceWithConfigure      = (*featureFlagResource)(nil)
	_ resource.ResourceWithImportState    = (*featureFlagResource)(nil)
	_ resource.ResourceWithValidateConfig = (*featureFlagResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*featureFlagResource)(nil)
)

func newFeatureFlagResource() resource.Resource { return &featureFlagResource{} }

type featureFlagModel struct {
	ID                types.String `tfsdk:"id"`
	Project           types.String `tfsdk:"project"`
	Key               types.String `tfsdk:"key"`
	Name              types.String `tfsdk:"name"`
	Type              types.String `tfsdk:"type"`
	Description       types.String `tfsdk:"description"`
	Tags              types.Set    `tfsdk:"tags"`
	ClientSideVisible types.Bool   `tfsdk:"client_side_visible"`
	Archived          types.Bool   `tfsdk:"archived"`
	Variations        types.List   `tfsdk:"variations"`
	ExpiresAt         types.String `tfsdk:"expires_at"`
	OwnerEmail        types.String `tfsdk:"owner_email"`
	Permanent         types.Bool   `tfsdk:"permanent"`
}

type variationModel struct {
	ID          types.String `tfsdk:"id"`
	Key         types.String `tfsdk:"key"`
	Name        types.String `tfsdk:"name"`
	Value       types.String `tfsdk:"value"`
	Description types.String `tfsdk:"description"`
}

func variationAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
		"id":          types.StringType,
		"key":         types.StringType,
		"name":        types.StringType,
		"value":       types.StringType,
		"description": types.StringType,
	}
}

func (r *featureFlagResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_feature_flag"
}

func (r *featureFlagResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A feature flag. Import with `<project>/<flag-key>`.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"project": schema.StringAttribute{
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"key": schema.StringAttribute{
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"name": schema.StringAttribute{Required: true},
			"type": schema.StringAttribute{
				Required:      true,
				Description:   "Flag type: Boolean, String, Number, or Json. Immutable.",
				Validators:    []validator.String{stringvalidator.OneOf("Boolean", "String", "Number", "Json")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"description":         schema.StringAttribute{Optional: true},
			"tags":                schema.SetAttribute{Optional: true, ElementType: types.StringType},
			"client_side_visible": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false)},
			"archived":            schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false)},
			"expires_at": schema.StringAttribute{
				Optional: true,
				Description: "Advisory date by which the flag is expected to be removed, as an RFC 3339 timestamp " +
					"(e.g. `2027-01-31T00:00:00Z`). Evaluation never changes when it passes; the flag is reported as stale " +
					"so it can be cleaned up. It must be in the future when it is set or changed. A date that has since " +
					"passed stays valid and causes no diff. Omitting it clears any expiry set on the flag.",
				Validators: []validator.String{rfc3339Validator{}},
			},
			"owner_email": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Email of the organization member responsible for the flag; they get its cleanup notices. " +
					"Compared case-insensitively. Set it to `\"\"` to leave the flag unowned. Omitting it leaves the " +
					"owner unmanaged: whatever the API assigned on create (the creating user, when that is a member " +
					"rather than a service token) or someone set in the dashboard is kept. Reads as `\"\"` when the " +
					"flag has no owner. Setting an owner needs the Pro plan or above; clearing one is always allowed.",
				Validators: []validator.String{ownerEmailValidator()},
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
					ownerEmailCaseInsensitive{},
				},
			},
			"permanent": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Description: "Marks a flag that is meant to stay (a kill switch, ops toggle or entitlement gate). " +
					"Permanent flags are never reported for cleanup or past expiry; evaluation never changes. " +
					"Can't be combined with expires_at. Set it to `false` to make the flag temporary. Omitting it " +
					"leaves the marker unmanaged: whatever is set in the dashboard is kept.",
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"variations": schema.ListNestedAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "Flag variations. Omit for Boolean flags (auto-seeded with true/false). Required for String/Number/Json flags. Variation keys are immutable; for Json flags, value holds the JSON document as a string.",
				PlanModifiers: []planmodifier.List{listplanmodifier.UseStateForUnknown()},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"id":          schema.StringAttribute{Computed: true},
						"key":         schema.StringAttribute{Required: true},
						"name":        schema.StringAttribute{Required: true},
						"value":       schema.StringAttribute{Required: true},
						"description": schema.StringAttribute{Optional: true},
					},
				},
			},
		},
	}
}

func (r *featureFlagResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg featureFlagModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if !resp.Diagnostics.HasError() && permanentConflictsWithExpiry(cfg.Permanent, cfg.ExpiresAt) {
		resp.Diagnostics.AddAttributeError(path.Root("permanent"), "permanent conflicts with expires_at",
			"A permanent flag can't have an expiry date. Remove expires_at, or set permanent = false.")
	}
	if resp.Diagnostics.HasError() || cfg.Type.IsUnknown() || cfg.Type.IsNull() {
		return
	}
	if cfg.Type.ValueString() == "Boolean" {
		if !cfg.Variations.IsNull() && !cfg.Variations.IsUnknown() {
			resp.Diagnostics.AddAttributeError(path.Root("variations"), "variations not allowed for Boolean flags",
				"Boolean flags are auto-seeded with true/false variations by the API. Remove the variations attribute.")
		}
	} else if cfg.Variations.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("variations"), "variations required",
			fmt.Sprintf("%s flags must declare their variations at creation.", cfg.Type.ValueString()))
	}
}

// ModifyPlan rejects at plan time what the API would refuse at apply:
//   - An expiry on a flag that is permanent only through state (permanent
//     not set in config, so its value is carried over). ValidateConfig catches
//     the case where both are in config.
//   - Changes to a flag that stays archived, other than clearing its owner,
//     permanent marker or expiry. Archived flags are read-only upstream. A
//     value still unknown at plan time can't be judged yet, so it only warns.
//
// A replacement (project, key or type changed) skips both checks: the first
// plan for it still carries the old state, but the flag that gets written is
// a new one, created from config.
func (r *featureFlagResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return // destroy
	}
	var plan, state featureFlagModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	hasState := !req.State.Raw.IsNull()
	if hasState {
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	}
	if resp.Diagnostics.HasError() || (hasState && replacesFlag(plan, state)) {
		return
	}
	if permanentConflictsWithExpiry(plan.Permanent, plan.ExpiresAt) {
		resp.Diagnostics.AddAttributeError(path.Root("expires_at"), "permanent flag can't have an expiry date",
			"permanent is true in state and not set in this configuration, so the flag stays permanent, and a "+
				"permanent flag can't have an expiry date. Set permanent = false to make it temporary, or remove expires_at.")
	}
	if !hasState || !state.Archived.ValueBool() || plan.Archived.IsUnknown() || !plan.Archived.ValueBool() {
		return
	}
	if refused := archivedFlagRefusals(planFlagUpdate(ctx, plan, state, &resp.Diagnostics)); len(refused) > 0 {
		resp.Diagnostics.AddError(fmt.Sprintf("featureflip_feature_flag %q is archived", plan.Key.ValueString()),
			fmt.Sprintf("An archived flag is read-only: only clearing owner_email, permanent or expires_at is allowed. "+
				"This plan also changes %s. Set archived = false to restore the flag in the same apply, or revert those changes.",
				strings.Join(refused, "; ")))
	}
	if unknown := unknownOnArchivedFlag(ctx, plan, &resp.Diagnostics); len(unknown) > 0 {
		resp.Diagnostics.AddWarning(fmt.Sprintf("featureflip_feature_flag %q is archived", plan.Key.ValueString()),
			fmt.Sprintf("%s won't be known until apply. An archived flag is read-only apart from clearing owner_email, "+
				"permanent or expires_at, so apply will fail if the value changes anything else. Set archived = false "+
				"to restore the flag in the same apply if it will.", strings.Join(unknown, ", ")))
	}
}

// replacesFlag reports a plan that replaces the flag: project, key and type
// are exactly the attributes with RequiresReplace. An unknown value may
// differ, so it counts as a replacement.
func replacesFlag(plan, state featureFlagModel) bool {
	return !plan.Project.Equal(state.Project) || !plan.Key.Equal(state.Key) || !plan.Type.Equal(state.Type)
}

// flagToModel converts an API flag to state. planVariations orders the state
// variation list: when non-null, state follows the plan's order (required for
// plan/state consistency); when null (Boolean flags, import), server order is used.
// priorExpiresAt and priorOwner keep the configured spelling of a value the
// server echoes back in another form.
func flagToModel(ctx context.Context, project string, f *client.Flag, planVariations types.List, planTags types.Set, priorExpiresAt, priorOwner types.String, diags *diag.Diagnostics) featureFlagModel {
	m := featureFlagModel{
		ID:                types.StringValue(f.ID),
		Project:           types.StringValue(project),
		Key:               types.StringValue(f.Key),
		Name:              types.StringValue(f.Name),
		Type:              types.StringValue(f.Type),
		Description:       types.StringPointerValue(f.Description),
		ClientSideVisible: types.BoolValue(f.ClientSideVisible),
		Archived:          types.BoolValue(f.IsArchived),
		ExpiresAt:         expiryToModel(priorExpiresAt, f.ExpiresAtUtc),
		OwnerEmail:        ownerToModel(priorOwner, f.Owner),
		Permanent:         types.BoolValue(f.IsPermanent),
	}

	if planTags.IsNull() && len(f.Tags) == 0 {
		m.Tags = types.SetNull(types.StringType)
	} else {
		tags, d := types.SetValueFrom(ctx, types.StringType, f.Tags)
		diags.Append(d...)
		m.Tags = tags
	}

	byKey := make(map[string]client.Variation, len(f.Variations))
	for _, v := range f.Variations {
		byKey[v.Key] = v
	}
	var ordered []client.Variation
	if !planVariations.IsNull() && !planVariations.IsUnknown() {
		var pm []variationModel
		diags.Append(planVariations.ElementsAs(ctx, &pm, false)...)
		if diags.HasError() {
			return m
		}
		for _, p := range pm {
			if v, ok := byKey[p.Key.ValueString()]; ok {
				ordered = append(ordered, v)
				delete(byKey, p.Key.ValueString())
			}
		}
		for _, v := range f.Variations { // out-of-band additions, appended
			if _, still := byKey[v.Key]; still {
				ordered = append(ordered, v)
			}
		}
	} else {
		ordered = f.Variations
	}

	vms := make([]variationModel, 0, len(ordered))
	for _, v := range ordered {
		vms = append(vms, variationModel{
			ID:          types.StringValue(v.ID),
			Key:         types.StringValue(v.Key),
			Name:        types.StringValue(v.Name),
			Value:       types.StringValue(v.Value),
			Description: types.StringPointerValue(v.Description),
		})
	}
	l, d := types.ListValueFrom(ctx, types.ObjectType{AttrTypes: variationAttrTypes()}, vms)
	diags.Append(d...)
	m.Variations = l
	return m
}

// flagToResourceModel is flagToModel for resource state. prior is the plan
// (Create, Update) or state (Read) whose spellings and null description are
// kept. An unowned flag reads as "", the value that clears an owner, so a
// config of "" plans clean against it.
func flagToResourceModel(ctx context.Context, project string, f *client.Flag, prior featureFlagModel, diags *diag.Diagnostics) featureFlagModel {
	m := flagToModel(ctx, project, f, prior.Variations, prior.Tags, prior.ExpiresAt, prior.OwnerEmail, diags)
	if prior.Description.IsNull() && f.Description != nil && *f.Description == "" {
		m.Description = types.StringNull()
	}
	if m.OwnerEmail.IsNull() {
		m.OwnerEmail = types.StringValue("")
	}
	return m
}

// tagsFromSet converts the tags set to a slice for the wire request. It
// always returns a non-nil slice: the API treats a JSON `null` tags value as
// "leave unchanged" but an empty array `[]` as "clear", and since tags is
// Optional-only (not Computed) Terraform expects omitting tags from config to
// actually clear them server-side.
func (r *featureFlagResource) tagsFromSet(ctx context.Context, s types.Set, diags *diag.Diagnostics) []string {
	tags := []string{}
	if s.IsNull() || s.IsUnknown() {
		return tags
	}
	diags.Append(s.ElementsAs(ctx, &tags, false)...)
	return tags
}

func (r *featureFlagResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan featureFlagModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	project := plan.Project.ValueString()

	creq := client.CreateFlagRequest{
		Key:               plan.Key.ValueString(),
		Name:              plan.Name.ValueString(),
		Type:              plan.Type.ValueString(),
		Description:       plan.Description.ValueStringPointer(),
		Tags:              r.tagsFromSet(ctx, plan.Tags, &resp.Diagnostics),
		ClientSideVisible: plan.ClientSideVisible.ValueBool(),
	}
	if !plan.ExpiresAt.IsNull() && !plan.ExpiresAt.IsUnknown() {
		wire, err := expiryWireValue(plan.ExpiresAt)
		if err != nil {
			resp.Diagnostics.AddAttributeError(path.Root("expires_at"), "Invalid expires_at", err.Error())
			return
		}
		creq.ExpiresAtUtc = &wire
	}
	// An omitted permanent is unknown here and sent as false, the API default.
	creq.IsPermanent = plan.Permanent.ValueBool()
	hintAttr := "expires_at"
	// "" means unowned: it is not sent (the API would read a blank email as
	// "none requested" and default the owner), and any default is cleared below.
	if !plan.OwnerEmail.IsNull() && !plan.OwnerEmail.IsUnknown() && plan.OwnerEmail.ValueString() != "" {
		creq.OwnerEmail = plan.OwnerEmail.ValueStringPointer()
		hintAttr = "owner_email"
	}
	if !plan.Variations.IsNull() && !plan.Variations.IsUnknown() {
		var pv []variationModel
		resp.Diagnostics.Append(plan.Variations.ElementsAs(ctx, &pv, false)...)
		if resp.Diagnostics.HasError() {
			return
		}
		for _, v := range pv {
			creq.InitialVariations = append(creq.InitialVariations, client.VariationInput{
				Key: v.Key.ValueString(), Name: v.Name.ValueString(), Value: v.Value.ValueString(),
				Description: v.Description.ValueStringPointer(),
			})
		}
	}

	f, err := r.client.CreateFlag(ctx, project, creq)
	if err != nil {
		resp.Diagnostics.AddError(fmt.Sprintf("Creating featureflip_feature_flag %q failed", plan.Key.ValueString()), withLifecycleHint(err, hintAttr))
		return
	}
	// The API makes a member caller the owner by default. An omitted
	// owner_email keeps that owner; owner_email = "" clears it. DELETE is
	// always allowed, whatever the plan.
	if shouldClearDefaultOwner(plan.OwnerEmail, f) {
		if err := r.client.ClearFlagOwner(ctx, project, f.Key); err != nil {
			// Track the flag (it exists) and fail: Terraform taints it and replaces it next apply.
			resp.Diagnostics.Append(resp.State.Set(ctx, flagToResourceModel(ctx, project, f, plan, &resp.Diagnostics))...)
			resp.Diagnostics.AddError(fmt.Sprintf("Clearing the default owner of featureflip_feature_flag %q failed", plan.Key.ValueString()), err.Error())
			return
		}
		f.Owner = nil
	}
	if plan.Archived.ValueBool() {
		if err := r.client.ArchiveFlag(ctx, project, f.Key); err != nil {
			// Track the flag (it exists) and fail: Terraform taints it and replaces it next apply.
			resp.Diagnostics.Append(resp.State.Set(ctx, flagToResourceModel(ctx, project, f, plan, &resp.Diagnostics))...)
			resp.Diagnostics.AddError(fmt.Sprintf("Archiving featureflip_feature_flag %q after create failed", plan.Key.ValueString()), err.Error())
			return
		}
		f.IsArchived = true
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, flagToResourceModel(ctx, project, f, plan, &resp.Diagnostics))...)
}

func (r *featureFlagResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state featureFlagModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var etag string
	f, err := r.client.GetFlag(ctx, state.Project.ValueString(), state.ID.ValueString(), client.CaptureETag(&etag))
	if client.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError(fmt.Sprintf("Reading featureflip_feature_flag %q failed", state.ID.ValueString()), err.Error())
		return
	}
	storeETag(ctx, resp.Private, privateETag, etag, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, flagToResourceModel(ctx, state.Project.ValueString(), f, state, &resp.Diagnostics))...)
}

func (r *featureFlagResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state, config featureFlagModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	project, key := plan.Project.ValueString(), plan.Key.ValueString()

	steps := planFlagUpdate(ctx, plan, state, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		keepPriorState(req, resp)
		return
	}
	// The ETag from the last read must still be current when the first write
	// lands. Only the flag PUT accepts If-Match, so it carries the check when
	// it comes first. Otherwise (a restore first, or lifecycle-only changes,
	// whose endpoints refuse If-Match) a conditional GET checks it before
	// anything is written: after a restore the PUT's ETag would be our own
	// write's, not the one the plan was made from. Either way a 412 comes
	// before any write, so writeIfUnchanged may run the update again, with
	// the steps reread recomputes.
	run := func(etag string) error {
		if etag != "" && len(steps) > 0 && steps[0] != stepPut {
			if _, err := r.client.GetFlag(ctx, project, key, client.IfMatch(etag)); err != nil {
				if client.IsPreconditionFailed(err) {
					return err
				}
				resp.Diagnostics.AddError(fmt.Sprintf("Reading featureflip_feature_flag %q before updating it failed", key), err.Error())
				keepPriorState(req, resp)
				return errReported
			}
		}
		for i, step := range steps {
			var err error
			attribute := ""
			switch step {
			case stepRestore:
				err = r.client.RestoreFlag(ctx, project, key)
			case stepPut:
				var ifMatch string
				if i == 0 {
					ifMatch = etag
				}
				err = r.client.UpdateFlag(ctx, project, key, client.UpdateFlagRequest{
					Name:              plan.Name.ValueString(),
					Description:       plan.Description.ValueStringPointer(),
					Tags:              r.tagsFromSet(ctx, plan.Tags, &resp.Diagnostics),
					ClientSideVisible: plan.ClientSideVisible.ValueBool(),
				}, client.IfMatch(ifMatch))
			case stepClearPermanent:
				attribute, err = "permanent", r.client.ClearFlagPermanent(ctx, project, key)
			case stepSetPermanent:
				attribute, err = "permanent", r.client.SetFlagPermanent(ctx, project, key)
			case stepClearExpiry:
				attribute, err = "expires_at", r.client.ClearFlagExpiry(ctx, project, key)
			case stepSetExpiry:
				attribute = "expires_at"
				var wire string
				if wire, err = expiryWireValue(plan.ExpiresAt); err == nil {
					err = r.client.SetFlagExpiry(ctx, project, key, wire)
				}
			case stepClearOwner:
				attribute, err = "owner_email", r.client.ClearFlagOwner(ctx, project, key)
			case stepSetOwner:
				attribute, err = "owner_email", r.client.SetFlagOwner(ctx, project, key, plan.OwnerEmail.ValueString())
			case stepVariations:
				if ok, wrote := r.reconcileVariations(ctx, project, key, plan.Variations, &resp.Diagnostics); !ok {
					if i == 0 && !wrote {
						keepPriorState(req, resp)
					}
					return errReported
				}
			case stepArchive:
				err = r.client.ArchiveFlag(ctx, project, key)
			}
			if client.IsPreconditionFailed(err) {
				return err
			}
			if err != nil {
				resp.Diagnostics.AddError(updateStepSummary(step, attribute, key), updateStepDetail(err, attribute))
				if i == 0 {
					// Nothing was written: state stays as it was. A failure
					// after an earlier step landed records the plan (see
					// the provider docs on partial updates).
					keepPriorState(req, resp)
				}
				return errReported
			}
		}
		return nil
	}
	// A retry runs the steps that move the flag from what the re-read found
	// to the plan, not from prior state: a step that fit prior state may no
	// longer fit the flag (an edit to a flag archived in the meantime).
	reread := func() (any, string, error) {
		var etag string
		f, err := r.client.GetFlag(ctx, project, key, client.CaptureETag(&etag))
		if err != nil {
			return nil, "", err
		}
		current := flagToResourceModel(ctx, project, f, state, &resp.Diagnostics)
		steps = planFlagUpdate(ctx, plan, current, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return nil, "", errReported
		}
		// Archived in Featureflip, as the plan has it, but the plan also
		// changes what the API refuses on an archived flag: those changes
		// were meant to land before the archive.
		if current.Archived.ValueBool() && !state.Archived.ValueBool() && len(archivedFlagRefusals(steps)) > 0 {
			resp.Diagnostics.AddError(conflictSummary("featureflip_feature_flag", key),
				fmt.Sprintf("Changed: archived. The plan also changes %s, which Featureflip refuses on an archived flag.\n\n%s",
					strings.Join(archivedFlagRefusals(steps), ", "), conflictDetail))
			return nil, "", errReported
		}
		return current, etag, nil
	}
	ok, err := writeIfUnchanged(ctx, req, resp, "featureflip_feature_flag", key, storedETag(ctx, req.Private, privateETag), run, reread)
	if !ok || err == errReported {
		return
	}
	if err != nil {
		addWriteError(&resp.Diagnostics, fmt.Sprintf("Updating featureflip_feature_flag %q failed", key), "featureflip_feature_flag", key, err)
		return
	}

	var newETag string
	f, err := r.client.GetFlag(ctx, project, key, client.CaptureETag(&newETag))
	if err != nil {
		keepPlanAfterWrite(ctx, req, resp, fmt.Sprintf("Re-reading featureflip_feature_flag %q after update failed", key), err, privateETag)
		return
	}
	storeETag(ctx, resp.Private, privateETag, newETag, &resp.Diagnostics)
	m := flagToResourceModel(ctx, project, f, plan, &resp.Diagnostics)
	// Unmanaged lifecycle attributes were planned from state. Keep that value
	// even if the dashboard moved it since the plan, or Terraform reports an
	// inconsistent result; the next Read picks up the new value.
	m.OwnerEmail = plannedIfUnmanaged(config.OwnerEmail, plan.OwnerEmail, m.OwnerEmail)
	m.Permanent = plannedIfUnmanaged(config.Permanent, plan.Permanent, m.Permanent)
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}

func updateStepSummary(step flagUpdateStep, attribute, key string) string {
	switch {
	case step == stepRestore:
		return fmt.Sprintf("Restoring featureflip_feature_flag %q failed", key)
	case step == stepArchive:
		return fmt.Sprintf("Archiving featureflip_feature_flag %q failed", key)
	case attribute != "":
		return fmt.Sprintf("Updating %s on featureflip_feature_flag %q failed", attribute, key)
	}
	return fmt.Sprintf("Updating featureflip_feature_flag %q failed", key)
}

func updateStepDetail(err error, attribute string) string {
	if attribute == "" {
		return err.Error()
	}
	return withLifecycleHint(err, attribute)
}

// reconcileVariations converges server variations to the planned list, keyed
// by variation key: extra keys are deleted, missing keys added, matching keys
// updated (unconditional PUT — idempotent upstream).
func (r *featureFlagResource) reconcileVariations(ctx context.Context, project, flag string, planned types.List, diags *diag.Diagnostics) (ok, wrote bool) {
	var pv []variationModel
	diags.Append(planned.ElementsAs(ctx, &pv, false)...)
	if diags.HasError() {
		return false, false
	}
	f, err := r.client.GetFlag(ctx, project, flag)
	if err != nil {
		diags.AddError("Reading flag variations for reconciliation failed", err.Error())
		return false, false
	}
	serverByKey := make(map[string]client.Variation, len(f.Variations))
	for _, v := range f.Variations {
		serverByKey[v.Key] = v
	}
	for _, p := range pv {
		k := p.Key.ValueString()
		if sv, exists := serverByKey[k]; exists {
			err = r.client.UpdateVariation(ctx, project, flag, sv.ID, client.UpdateVariationRequest{
				Name: p.Name.ValueString(), Value: p.Value.ValueString(), Description: p.Description.ValueStringPointer(),
			})
			delete(serverByKey, k)
		} else {
			_, err = r.client.AddVariation(ctx, project, flag, client.VariationInput{
				Key: k, Name: p.Name.ValueString(), Value: p.Value.ValueString(), Description: p.Description.ValueStringPointer(),
			})
		}
		if err != nil {
			diags.AddError(fmt.Sprintf("Reconciling variation %q failed", k), err.Error())
			return false, wrote
		}
		wrote = true
	}
	for k, sv := range serverByKey {
		if err := r.client.DeleteVariation(ctx, project, flag, sv.ID); err != nil {
			msg := err.Error()
			if client.HasCode(err, "VARIATION_HAS_DEPENDENTS") {
				msg += "\n\nThe variation is referenced by targeting rules or used as a default/prerequisite variation. Update those references first."
			}
			diags.AddError(fmt.Sprintf("Deleting variation %q failed", k), msg)
			return false, wrote
		}
		wrote = true
	}
	return true, wrote
}

func (r *featureFlagResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state featureFlagModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.DeleteFlag(ctx, state.Project.ValueString(), state.Key.ValueString())
	if err != nil && !client.IsNotFound(err) {
		msg := err.Error()
		if client.HasCode(err, "FLAG_HAS_DEPENDENTS") {
			msg += "\n\nOther flags list this flag as a prerequisite. Remove those prerequisites first, or set archived = true instead of destroying."
		}
		resp.Diagnostics.AddError(fmt.Sprintf("Deleting featureflip_feature_flag %q failed", state.Key.ValueString()), msg)
	}
}

func (r *featureFlagResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts, err := splitImportID(req.ID, 2, "<project>/<flag-key>")
	if err != nil {
		resp.Diagnostics.AddError("Invalid import ID", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), parts[1])...)
}
