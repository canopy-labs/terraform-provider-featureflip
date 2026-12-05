package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf16"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

type flagEnvironmentResource struct{ resourceWithClient }

var (
	_ resource.Resource                   = (*flagEnvironmentResource)(nil)
	_ resource.ResourceWithConfigure      = (*flagEnvironmentResource)(nil)
	_ resource.ResourceWithImportState    = (*flagEnvironmentResource)(nil)
	_ resource.ResourceWithValidateConfig = (*flagEnvironmentResource)(nil)
)

func newFlagEnvironmentResource() resource.Resource { return &flagEnvironmentResource{} }

type flagEnvModel struct {
	ID               types.String `tfsdk:"id"`
	Project          types.String `tfsdk:"project"`
	Flag             types.String `tfsdk:"flag"`
	Environment      types.String `tfsdk:"environment"`
	Enabled          types.Bool   `tfsdk:"enabled"`
	DefaultVariation types.String `tfsdk:"default_variation"`
	Strategy         types.String `tfsdk:"strategy"`
	Prerequisites    types.List   `tfsdk:"prerequisites"`
	Rules            types.List   `tfsdk:"rules"`
}

type prereqModel struct {
	Flag      types.String `tfsdk:"flag"`
	Variation types.String `tfsdk:"variation"`
}

func prereqAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{"flag": types.StringType, "variation": types.StringType}
}

type ruleModel struct {
	ID                types.String `tfsdk:"id"`
	Description       types.String `tfsdk:"description"`
	Variation         types.String `tfsdk:"variation"`
	RolloutPercentage types.Int64  `tfsdk:"rollout_percentage"`
	Segment           types.String `tfsdk:"segment"`
	ConditionGroups   types.List   `tfsdk:"condition_groups"`
	BucketBy          types.String `tfsdk:"bucket_by"`
}

type conditionGroupModel struct {
	Operator   types.String `tfsdk:"operator"`
	Conditions types.List   `tfsdk:"conditions"`
}

func conditionGroupAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
		"operator":   types.StringType,
		"conditions": types.ListType{ElemType: types.ObjectType{AttrTypes: conditionAttrTypes()}},
	}
}

func ruleAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
		"id":                 types.StringType,
		"description":        types.StringType,
		"variation":          types.StringType,
		"rollout_percentage": types.Int64Type,
		"segment":            types.StringType,
		"condition_groups":   types.ListType{ElemType: types.ObjectType{AttrTypes: conditionGroupAttrTypes()}},
		"bucket_by":          types.StringType,
	}
}

func (r *flagEnvironmentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_flag_environment"
}

func (r *flagEnvironmentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Per-environment configuration of a feature flag: on/off state, fallthrough, prerequisites, and targeting rules. " +
			"When `rules` is set it is AUTHORITATIVE: Terraform owns every rule in this flag-environment and removes rules created elsewhere. " +
			"Import with `<project>/<flag>/<environment>` (imports identifiers only; add rules/prerequisites to config to manage them). " +
			"Destroying this resource deletes the managed targeting rules and DISABLES the flag in this environment; the fallthrough " +
			"configuration (default variation/strategy) is left in place.",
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
			"flag": schema.StringAttribute{
				Required:      true,
				Description:   "Flag key.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"environment": schema.StringAttribute{
				Required:      true,
				Description:   "Environment key.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"enabled": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false)},
			"default_variation": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "Variation KEY served as fallthrough. Defaults to the server-side default when omitted.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"strategy": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Validators:    []validator.String{stringvalidator.OneOf("SingleVariation", "PercentageRollout", "TargetedRollout")},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"prerequisites": schema.ListNestedAttribute{
				Optional:    true,
				Description: "Prerequisite flags. Omit to leave prerequisites unmanaged; set (even empty) to replace wholesale.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"flag":      schema.StringAttribute{Required: true, Description: "Prerequisite flag key."},
						"variation": schema.StringAttribute{Required: true, Description: "Expected variation key of the prerequisite flag."},
					},
				},
			},
			"rules": schema.ListNestedAttribute{
				Optional:    true,
				Description: "Ordered targeting rules (list position = priority). Authoritative when set.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"id":          schema.StringAttribute{Computed: true},
						"description": schema.StringAttribute{Optional: true},
						"variation":   schema.StringAttribute{Required: true, Description: "Variation KEY served when the rule matches."},
						"rollout_percentage": schema.Int64Attribute{
							Optional:   true,
							Validators: []validator.Int64{int64validator.Between(0, 100)},
						},
						"segment": schema.StringAttribute{Optional: true, Description: "Segment KEY this rule targets."},
						"bucket_by": schema.StringAttribute{
							Optional: true,
							Computed: true,
							// A real default, not plain Optional+Computed: Terraform pairs list
							// elements with prior state by index, so an omitted value would
							// otherwise inherit (or, once unknown, let the server keep) whatever
							// rule used to sit at that position — removing or reordering a rule
							// would silently move another rule's bucketing onto it.
							Default: stringdefault.StaticString("user_id"),
							Description: "Context attribute a percentage rollout hashes on. Defaults to `user_id` (the server's name for the user id; " +
								"`userId` is an alias the server stores as `user_id`, so write `user_id`). A context without this attribute skips the rule, " +
								"even at 100%. Only meaningful with `rollout_percentage`: a rule without one never hashes and always reads back `user_id`. " +
								"**Changing it re-buckets the rollout: users may switch variations.** Omitting it means `user_id`, so removing it from the " +
								"config resets a rule that bucketed on another attribute.",
							Validators: []validator.String{bucketByValidator{}},
						},
						"condition_groups": schema.ListNestedAttribute{
							Optional: true,
							NestedObject: schema.NestedAttributeObject{
								Attributes: map[string]schema.Attribute{
									"operator": schema.StringAttribute{
										Required:   true,
										Validators: []validator.String{stringvalidator.OneOf("And", "Or")},
									},
									"conditions": conditionsSchemaAttribute(true),
								},
							},
						},
					},
				},
			},
		},
	}
}

func flagEnvID(project, flag, env string) string { return project + "/" + flag + "/" + env }

// variationMaps returns key→id and id→key lookups for a flag's variations, and
// the id of the variation the server falls back to when the environment has no
// configuration yet (see unconfiguredVariationID).
func (r *flagEnvironmentResource) variationMaps(ctx context.Context, project, flag string) (map[string]string, map[string]string, string, error) {
	f, err := r.client.GetFlag(ctx, project, flag)
	if err != nil {
		return nil, nil, "", err
	}
	idByKey := make(map[string]string, len(f.Variations))
	keyByID := make(map[string]string, len(f.Variations))
	for _, v := range f.Variations {
		idByKey[v.Key] = v.ID
		keyByID[v.ID] = v.Key
	}
	return idByKey, keyByID, serverDefaultVariationID(f), nil
}

// unconfiguredVariationID is what the API reports as defaultVariationId for an
// environment that has no configuration for the flag yet: one created after the
// flag. Sending it back is a 400, so apply substitutes serverDefaultVariationID.
const unconfiguredVariationID = "00000000-0000-0000-0000-000000000000"

// serverDefaultVariationID mirrors the server's FeatureFlag.SelectDefaultVariation:
// a boolean flag's "false" variation, otherwise the first one.
func serverDefaultVariationID(f *client.Flag) string {
	if f.Type == "Boolean" {
		for _, v := range f.Variations {
			if v.Key == "false" {
				return v.ID
			}
		}
	}
	if len(f.Variations) > 0 {
		return f.Variations[0].ID
	}
	return ""
}

// flagEnvETags are the ETags of the two reads a flag-environment's state is
// built from: its configuration (enabled, fallthrough, prerequisites) and, when
// rules are managed, its targeting. "" is none.
type flagEnvETags struct{ config, targeting string }

func storedFlagEnvETags[T any, P providerData[T]](ctx context.Context, p P) flagEnvETags {
	return flagEnvETags{config: storedETag(ctx, p, privateETag), targeting: storedETag(ctx, p, privateTargetingETag)}
}

func storeFlagEnvETags[T any, P providerData[T]](ctx context.Context, p P, etags flagEnvETags, diags *diag.Diagnostics) {
	storeETag(ctx, p, privateETag, etags.config, diags)
	storeETag(ctx, p, privateTargetingETag, etags.targeting, diags)
}

// apply converges the server to the plan and fills computed fields in *plan.
// Shared by Create and Update. prior holds the ETags of the last read (none on
// Create); apply returns those of the state it leaves.
//
// Before anything is written it checks both prior ETags are still current, so
// a change made since the plan fails with 412 instead of being overwritten:
// the targeting ETag with a conditional GET (the rule writes take no targeting
// ETag), then the configuration ETag on the configuration PUT, the first write.
// The targeting check must come first, because the PUT and the toggle change
// the targeting ETag too. Either check failing is returned as the 412 error,
// with nothing written yet. Every other failure is added to diags, and the
// error says how far apply got: errNotWritten before the first write, a
// *readBackError when only a read after the writes failed (nothing is added
// to diags then: the caller decides whether that fails the apply).
func (r *flagEnvironmentResource) apply(ctx context.Context, plan *flagEnvModel, prior flagEnvETags, diags *diag.Diagnostics) (flagEnvETags, error) {
	var etags flagEnvETags
	project, flag, env := plan.Project.ValueString(), plan.Flag.ValueString(), plan.Environment.ValueString()
	addr := flagEnvID(project, flag, env)
	rulesManaged := !plan.Rules.IsNull() && !plan.Rules.IsUnknown()

	varIDByKey, varKeyByID, fallbackVarID, err := r.variationMaps(ctx, project, flag)
	if err != nil {
		diags.AddError(fmt.Sprintf("Reading flag %q for featureflip_flag_environment failed", flag), err.Error())
		return etags, errNotWritten
	}
	cfg, err := r.client.GetFlagEnvConfig(ctx, project, flag, env)
	if err != nil {
		diags.AddError(fmt.Sprintf("Reading flag environment config for %s/%s/%s failed", project, flag, env), err.Error())
		return etags, errNotWritten
	}

	// --- targeting precondition ---
	// A stored targeting ETag means the configuration existed at the last
	// read, so this GET can't 404 the way it can before the PUT below creates
	// the configuration of an environment added after the flag.
	var tc *client.TargetingConfig
	if rulesManaged && prior.targeting != "" {
		if tc, err = r.client.GetTargeting(ctx, project, flag, env, client.IfMatch(prior.targeting)); err != nil {
			if client.IsPreconditionFailed(err) {
				return etags, err
			}
			diags.AddError(fmt.Sprintf("Reading targeting rules for %s failed", addr), err.Error())
			return etags, errNotWritten
		}
	}

	// --- fallthrough config PUT ---
	defaultVarID := cfg.DefaultVariationID
	if defaultVarID == "" || defaultVarID == unconfiguredVariationID {
		defaultVarID = fallbackVarID
	}
	if !plan.DefaultVariation.IsNull() && !plan.DefaultVariation.IsUnknown() {
		id, ok := varIDByKey[plan.DefaultVariation.ValueString()]
		if !ok {
			diags.AddAttributeError(path.Root("default_variation"), "Unknown variation key",
				fmt.Sprintf("flag %q has no variation with key %q", flag, plan.DefaultVariation.ValueString()))
			return etags, errNotWritten
		}
		defaultVarID = id
	}
	var strategy *string
	switch {
	case !plan.Strategy.IsNull() && !plan.Strategy.IsUnknown():
		strategy = plan.Strategy.ValueStringPointer()
	case cfg.Strategy != "":
		strategy = &cfg.Strategy
	}
	var prereqs []client.Prerequisite // nil → "prerequisites":null → unmanaged upstream
	if !plan.Prerequisites.IsNull() && !plan.Prerequisites.IsUnknown() {
		var pm []prereqModel
		diags.Append(plan.Prerequisites.ElementsAs(ctx, &pm, false)...)
		if diags.HasError() {
			return etags, errNotWritten
		}
		prereqs = make([]client.Prerequisite, 0, len(pm))
		for _, p := range pm {
			prereqs = append(prereqs, client.Prerequisite{
				PrerequisiteFlagKey:  p.Flag.ValueString(),
				ExpectedVariationKey: p.Variation.ValueString(),
			})
		}
	}
	if err := r.client.UpdateFlagEnvConfig(ctx, project, flag, env, client.UpdateFlagEnvConfigRequest{
		DefaultVariationID: defaultVarID,
		Strategy:           strategy,
		Prerequisites:      prereqs,
	}, client.IfMatch(prior.config)); err != nil {
		if client.IsPreconditionFailed(err) {
			return etags, err
		}
		diags.AddError(fmt.Sprintf("Updating flag environment config for %s/%s/%s failed", project, flag, env), err.Error())
		return etags, errNotWritten // the first write
	}

	// --- toggle ---
	if cfg.IsEnabled != plan.Enabled.ValueBool() {
		if err := r.client.ToggleFlag(ctx, project, flag, env, plan.Enabled.ValueBool()); err != nil {
			diags.AddError(fmt.Sprintf("Toggling flag %s/%s/%s failed", project, flag, env), err.Error())
			return etags, nil
		}
	}

	// --- rules (authoritative when set) ---
	if rulesManaged {
		var rm []ruleModel
		diags.Append(plan.Rules.ElementsAs(ctx, &rm, false)...)
		if diags.HasError() {
			return etags, nil
		}
		segIDByKey := map[string]string{}
		inputs := make([]client.RuleInput, len(rm))
		for i, m := range rm {
			in, ok := r.ruleInput(ctx, project, flag, m, varIDByKey, segIDByKey, diags)
			if !ok {
				return etags, nil
			}
			inputs[i] = in
		}

		if tc == nil {
			if tc, err = r.client.GetTargeting(ctx, project, flag, env); err != nil {
				diags.AddError(fmt.Sprintf("Reading targeting rules for %s/%s/%s failed", project, flag, env), err.Error())
				return etags, nil
			}
		}
		server := tc.Rules

		finalIDs := make([]string, 0, len(inputs))
		for i, in := range inputs {
			if i < len(server) {
				// An unchanged rule is not written: every rule PUT counts as a
				// manual edit and pauses a running rollout ramp on that rule.
				if ruleUnchanged(server[i], in) {
					finalIDs = append(finalIDs, server[i].ID)
					continue
				}
				if err := r.client.UpdateRule(ctx, project, flag, env, server[i].ID, in); err != nil {
					diags.AddError(fmt.Sprintf("Updating targeting rule %d for %s/%s/%s failed", i, project, flag, env), err.Error())
					return etags, nil
				}
				finalIDs = append(finalIDs, server[i].ID)
			} else {
				created, err := r.client.CreateRule(ctx, project, flag, env, in)
				if err != nil {
					diags.AddError(fmt.Sprintf("Creating targeting rule %d for %s/%s/%s failed", i, project, flag, env), err.Error())
					return etags, nil
				}
				finalIDs = append(finalIDs, created.ID)
			}
		}
		for i := len(inputs); i < len(server); i++ {
			if err := r.client.DeleteRule(ctx, project, flag, env, server[i].ID); err != nil {
				diags.AddError(fmt.Sprintf("Deleting surplus targeting rule for %s/%s/%s failed", project, flag, env), err.Error())
				return etags, nil
			}
		}
		if len(finalIDs) > 1 {
			if err := r.client.ReorderRules(ctx, project, flag, env, finalIDs); err != nil {
				diags.AddError(fmt.Sprintf("Reordering targeting rules for %s/%s/%s failed", project, flag, env), err.Error())
				return etags, nil
			}
		}

		// Fill computed rule IDs and bucket_by back into the plan, preserving
		// plan order/values. bucket_by is unknown when the config omits it, so
		// resolve it from the server's copy of the final rule.
		// The last write to targeting is done, so this read's ETag is the one to keep.
		after, err := r.client.GetTargeting(ctx, project, flag, env, client.CaptureETag(&etags.targeting))
		if err != nil {
			return etags, &readBackError{fmt.Sprintf("Re-reading targeting rules for %s/%s/%s failed", project, flag, env), err}
		}
		bucketByID := make(map[string]string, len(after.Rules))
		for _, sr := range after.Rules {
			bucketByID[sr.ID] = sr.BucketBy
		}
		for i := range rm {
			rm[i].ID = types.StringValue(finalIDs[i])
			if rm[i].BucketBy.IsUnknown() || rm[i].BucketBy.IsNull() {
				rm[i].BucketBy = types.StringValue(bucketByID[finalIDs[i]])
			}
		}
		rules, d := types.ListValueFrom(ctx, types.ObjectType{AttrTypes: ruleAttrTypes()}, rm)
		diags.Append(d...)
		plan.Rules = rules
	}

	// --- fill remaining computed fields from the server ---
	// Read after every write, so the ETag kept is current.
	cfg, err = r.client.GetFlagEnvConfig(ctx, project, flag, env, client.CaptureETag(&etags.config))
	if err != nil {
		return etags, &readBackError{fmt.Sprintf("Re-reading flag environment config for %s/%s/%s failed", project, flag, env), err}
	}
	plan.ID = types.StringValue(addr)
	if plan.DefaultVariation.IsNull() || plan.DefaultVariation.IsUnknown() {
		plan.DefaultVariation = types.StringValue(varKeyByID[cfg.DefaultVariationID])
	}
	if plan.Strategy.IsNull() || plan.Strategy.IsUnknown() {
		if cfg.Strategy == "" {
			plan.Strategy = types.StringNull()
		} else {
			plan.Strategy = types.StringValue(cfg.Strategy)
		}
	}
	plan.Enabled = types.BoolValue(cfg.IsEnabled)
	return etags, nil
}

func knownString(v types.String) bool { return !v.IsNull() && !v.IsUnknown() }

// errNotWritten is apply failing before its first write, with the failure
// already in diags.
var errNotWritten = errors.New("failed before writing")

// readBackError is a read after apply's writes failing.
type readBackError struct {
	summary string
	err     error
}

func (e *readBackError) Error() string { return e.summary + ": " + e.err.Error() }

// ruleUnchanged reports whether the server rule already holds what in would
// write. The API returns an absent description as "" and does not keep
// condition-group or condition order, so those compare loosely. Anything it
// can't prove equal counts as changed, which only costs a redundant PUT.
func ruleUnchanged(server client.TargetingRule, in client.RuleInput) bool {
	deref := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	if deref(server.Description) != deref(in.Description) || server.VariationID != in.VariationID {
		return false
	}
	if (server.RolloutPercentage == nil) != (in.RolloutPercentage == nil) ||
		(in.RolloutPercentage != nil && *server.RolloutPercentage != *in.RolloutPercentage) {
		return false
	}
	if (server.UserSegmentID == nil) != (in.UserSegmentID == nil) ||
		(in.UserSegmentID != nil && *server.UserSegmentID != *in.UserSegmentID) {
		return false
	}
	// A nil in.BucketBy leaves the attribute alone server-side, so it never
	// makes a rule changed.
	if in.BucketBy != nil && *in.BucketBy != server.BucketBy {
		return false
	}
	if len(server.ConditionGroups) != len(in.ConditionGroups) {
		return false
	}
	got := reorderConditionGroupsLike(in.ConditionGroups, server.ConditionGroups)
	for i, want := range in.ConditionGroups {
		if got[i].Operator != want.Operator || len(got[i].Conditions) != len(want.Conditions) {
			return false
		}
		for j := range want.Conditions {
			if !conditionsEqual(got[i].Conditions[j], want.Conditions[j]) {
				return false
			}
		}
	}
	return true
}

func (r *flagEnvironmentResource) ruleInput(ctx context.Context, project, flag string, m ruleModel, varIDByKey, segIDByKey map[string]string, diags *diag.Diagnostics) (client.RuleInput, bool) {
	in := client.RuleInput{
		Description:     m.Description.ValueStringPointer(),
		ConditionGroups: []client.ConditionGroup{},
	}
	varID, ok := varIDByKey[m.Variation.ValueString()]
	if !ok {
		diags.AddError("Unknown variation key in targeting rule",
			fmt.Sprintf("flag %q has no variation with key %q", flag, m.Variation.ValueString()))
		return in, false
	}
	in.VariationID = varID
	if !m.RolloutPercentage.IsNull() {
		in.RolloutPercentage = m.RolloutPercentage.ValueInt64Pointer()
	}
	if !m.BucketBy.IsNull() && !m.BucketBy.IsUnknown() {
		in.BucketBy = m.BucketBy.ValueStringPointer()
	}
	if !m.Segment.IsNull() {
		key := m.Segment.ValueString()
		segID, cached := segIDByKey[key]
		if !cached {
			seg, err := r.client.GetSegment(ctx, project, key)
			if err != nil {
				diags.AddError(fmt.Sprintf("Unknown segment key %q in targeting rule for flag %q", key, flag), err.Error())
				return in, false
			}
			segID = seg.ID
			segIDByKey[key] = segID
		}
		in.UserSegmentID = &segID
	}
	if !m.ConditionGroups.IsNull() {
		var gm []conditionGroupModel
		diags.Append(m.ConditionGroups.ElementsAs(ctx, &gm, false)...)
		if diags.HasError() {
			return in, false
		}
		for _, g := range gm {
			conds, ok := conditionsFromList(ctx, g.Conditions, diags)
			if !ok {
				return in, false
			}
			in.ConditionGroups = append(in.ConditionGroups, client.ConditionGroup{
				Operator:   g.Operator.ValueString(),
				Conditions: conds,
			})
		}
	}
	return in, true
}

func (r *flagEnvironmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan flagEnvModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	etags, err := r.apply(ctx, &plan, flagEnvETags{}, &resp.Diagnostics) // no If-Match, so no 412
	var rb *readBackError
	if errors.As(err, &rb) {
		resp.Diagnostics.AddError(rb.summary, rb.err.Error())
	}
	if resp.Diagnostics.HasError() {
		return
	}
	storeFlagEnvETags(ctx, resp.Private, etags, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *flagEnvironmentResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan flagEnvModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	addr := flagEnvID(plan.Project.ValueString(), plan.Flag.ValueString(), plan.Environment.ValueString())
	var etags flagEnvETags
	planned := plan
	run := func(prior flagEnvETags) (err error) {
		plan = planned // apply fills computed values in; a retry starts over
		etags, err = r.apply(ctx, &plan, prior, &resp.Diagnostics)
		return err
	}
	reread := func() (any, flagEnvETags, error) {
		var state flagEnvModel
		if resp.Diagnostics.Append(req.State.Get(ctx, &state)...); resp.Diagnostics.HasError() {
			return nil, flagEnvETags{}, errReported
		}
		var plannedRules []ruleModel
		if !planned.Rules.IsNull() && !planned.Rules.IsUnknown() {
			resp.Diagnostics.Append(planned.Rules.ElementsAs(ctx, &plannedRules, false)...)
		}
		m, etags, found := r.read(ctx, state, plannedRules, &resp.Diagnostics)
		if !found {
			return nil, etags, fmt.Errorf("%s no longer exists", addr)
		}
		if resp.Diagnostics.HasError() {
			return nil, etags, errReported
		}
		return m, etags, nil
	}
	ok, err := writeIfUnchanged(ctx, req, resp, "featureflip_flag_environment", addr, storedFlagEnvETags(ctx, req.Private), run, reread)
	var rb *readBackError
	switch {
	case !ok:
		return
	case errors.Is(err, errNotWritten):
		keepPriorState(req, resp)
		return
	case errors.As(err, &rb):
		keepPlanAfterWrite(ctx, req, resp, rb.summary, rb.err, privateETag, privateTargetingETag)
		return
	case resp.Diagnostics.HasError():
		return
	case err != nil:
		addWriteError(&resp.Diagnostics, "", "featureflip_flag_environment", addr, err)
		return
	}
	storeFlagEnvETags(ctx, resp.Private, etags, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

func (r *flagEnvironmentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state flagEnvModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	m, etags, found := r.read(ctx, state, nil, &resp.Diagnostics)
	if !found {
		resp.State.RemoveResource(ctx)
		return
	}
	if resp.Diagnostics.HasError() {
		return
	}
	// Unmanaged rules leave no targeting ETag, dropping any kept before.
	storeFlagEnvETags(ctx, resp.Private, etags, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}

// read is the flag-environment as Read maps it from state, and the ETags of
// its reads. found is false when the flag or environment no longer exists;
// other failures are added to diags.
// read refreshes state from the API. planned, when given, holds the rules of
// the plan being applied: a rule that is not in state yet (one this update
// added) is normalized against the planned rule at its position instead,
// provided that rule has no ID yet or the same one.
func (r *flagEnvironmentResource) read(ctx context.Context, state flagEnvModel, planned []ruleModel, diags *diag.Diagnostics) (_ flagEnvModel, etags flagEnvETags, found bool) {
	project, flag, env := state.Project.ValueString(), state.Flag.ValueString(), state.Environment.ValueString()

	_, varKeyByID, _, err := r.variationMaps(ctx, project, flag)
	if client.IsNotFound(err) {
		return state, etags, false
	}
	if err != nil {
		diags.AddError(fmt.Sprintf("Reading flag %q for featureflip_flag_environment failed", flag), err.Error())
		return state, etags, true
	}
	cfg, err := r.client.GetFlagEnvConfig(ctx, project, flag, env, client.CaptureETag(&etags.config))
	if client.IsNotFound(err) {
		return state, etags, false
	}
	if err != nil {
		diags.AddError(fmt.Sprintf("Reading flag environment config for %s/%s/%s failed", project, flag, env), err.Error())
		return state, etags, true
	}

	state.ID = types.StringValue(flagEnvID(project, flag, env))
	state.Enabled = types.BoolValue(cfg.IsEnabled)
	state.DefaultVariation = types.StringValue(varKeyByID[cfg.DefaultVariationID])
	if cfg.Strategy == "" {
		state.Strategy = types.StringNull()
	} else {
		state.Strategy = types.StringValue(cfg.Strategy)
	}

	// Prerequisites: only refreshed when managed (non-null in state).
	if !state.Prerequisites.IsNull() {
		pms := make([]prereqModel, 0, len(cfg.Prerequisites))
		for _, p := range cfg.Prerequisites {
			pms = append(pms, prereqModel{
				Flag:      types.StringValue(p.PrerequisiteFlagKey),
				Variation: types.StringValue(p.ExpectedVariationKey),
			})
		}
		l, d := types.ListValueFrom(ctx, types.ObjectType{AttrTypes: prereqAttrTypes()}, pms)
		diags.Append(d...)
		state.Prerequisites = l
	}

	// Rules: only refreshed when managed (non-null in state).
	if !state.Rules.IsNull() {
		// Index prior state rules by ID so each server rule can be realigned
		// (condition-group/condition order) and normalized (null-vs-"" for
		// description) against its last known-good shape.
		var priorRules []ruleModel
		diags.Append(state.Rules.ElementsAs(ctx, &priorRules, false)...)
		if diags.HasError() {
			return state, etags, true
		}
		if planned == nil {
			// A rule recorded with the plan after a failed read-back has no
			// ID yet: it is normalized against its position the same way.
			planned = priorRules
		}
		priorByID := make(map[string]ruleModel, len(priorRules))
		for _, p := range priorRules {
			if !p.ID.IsNull() && !p.ID.IsUnknown() {
				priorByID[p.ID.ValueString()] = p
			}
		}

		tc, err := r.client.GetTargeting(ctx, project, flag, env, client.CaptureETag(&etags.targeting))
		if err != nil {
			diags.AddError(fmt.Sprintf("Reading targeting rules for %s/%s/%s failed", project, flag, env), err.Error())
			return state, etags, true
		}
		segKeyByID := map[string]string{}
		needSegments := false
		for _, rule := range tc.Rules {
			if rule.UserSegmentID != nil {
				needSegments = true
			}
		}
		if needSegments {
			segs, err := r.client.ListSegments(ctx, project)
			if err != nil {
				diags.AddError(fmt.Sprintf("Listing segments to resolve rule targets for %s failed", project), err.Error())
				return state, etags, true
			}
			for _, s := range segs {
				segKeyByID[s.ID] = s.Key
			}
		}
		rms := make([]ruleModel, 0, len(tc.Rules))
		for i, rule := range tc.Rules {
			prior, hasPrior := priorByID[rule.ID]
			if !hasPrior && i < len(planned) && (!knownString(planned[i].ID) || planned[i].ID.ValueString() == rule.ID) {
				prior, hasPrior = planned[i], true
			}

			m := ruleModel{
				ID:          types.StringValue(rule.ID),
				Description: types.StringPointerValue(rule.Description),
				Variation:   types.StringValue(varKeyByID[rule.VariationID]),
				BucketBy:    types.StringValue(rule.BucketBy),
			}
			// The backend normalizes an absent description to "" — don't
			// manufacture drift for rules configured without one (same guard
			// as resource_segment.go's description handling).
			if hasPrior && prior.Description.IsNull() && rule.Description != nil && *rule.Description == "" {
				m.Description = types.StringNull()
			}
			if rule.RolloutPercentage != nil {
				m.RolloutPercentage = types.Int64Value(*rule.RolloutPercentage)
			} else {
				m.RolloutPercentage = types.Int64Null()
			}
			if rule.UserSegmentID != nil {
				m.Segment = types.StringValue(segKeyByID[*rule.UserSegmentID])
			} else {
				m.Segment = types.StringNull()
			}
			// Realign condition groups (and their nested conditions) to the
			// prior state's order — the API does not preserve condition-list
			// order (see reorderConditionsLike / reorderConditionGroupsLike).
			if hasPrior && !prior.ConditionGroups.IsNull() && !prior.ConditionGroups.IsUnknown() {
				var pgm []conditionGroupModel
				diags.Append(prior.ConditionGroups.ElementsAs(ctx, &pgm, false)...)
				if diags.HasError() {
					return state, etags, true
				}
				priorGroups := make([]client.ConditionGroup, 0, len(pgm))
				for _, pg := range pgm {
					conds, ok := conditionsFromList(ctx, pg.Conditions, diags)
					if !ok {
						return state, etags, true
					}
					priorGroups = append(priorGroups, client.ConditionGroup{
						Operator:   pg.Operator.ValueString(),
						Conditions: conds,
					})
				}
				rule.ConditionGroups = reorderConditionGroupsLike(priorGroups, rule.ConditionGroups)
			}
			gms := make([]conditionGroupModel, 0, len(rule.ConditionGroups))
			for _, g := range rule.ConditionGroups {
				gms = append(gms, conditionGroupModel{
					Operator:   types.StringValue(g.Operator),
					Conditions: conditionsToList(ctx, g.Conditions, diags),
				})
			}
			gl, d := types.ListValueFrom(ctx, types.ObjectType{AttrTypes: conditionGroupAttrTypes()}, gms)
			diags.Append(d...)
			// Only coerce an empty result to null when there's no prior state to
			// tell us the config held an explicit `[]` — an explicit empty list
			// must round-trip as `[]`, not null (same pattern as segmentToModel's
			// keepNullConditions guard).
			if len(rule.ConditionGroups) == 0 && (!hasPrior || prior.ConditionGroups.IsNull()) {
				gl = types.ListNull(types.ObjectType{AttrTypes: conditionGroupAttrTypes()})
			}
			m.ConditionGroups = gl
			rms = append(rms, m)
		}
		rl, d := types.ListValueFrom(ctx, types.ObjectType{AttrTypes: ruleAttrTypes()}, rms)
		diags.Append(d...)
		state.Rules = rl
	}

	return state, etags, true
}

func (r *flagEnvironmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state flagEnvModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	project, flag, env := state.Project.ValueString(), state.Flag.ValueString(), state.Environment.ValueString()

	if !state.Rules.IsNull() {
		tc, err := r.client.GetTargeting(ctx, project, flag, env)
		if err != nil && !client.IsNotFound(err) {
			resp.Diagnostics.AddError(fmt.Sprintf("Reading targeting rules for %s/%s/%s destroy failed", project, flag, env), err.Error())
			return
		}
		if tc != nil {
			for _, rule := range tc.Rules {
				if err := r.client.DeleteRule(ctx, project, flag, env, rule.ID); err != nil && !client.IsNotFound(err) {
					resp.Diagnostics.AddError(fmt.Sprintf("Deleting targeting rule for %s/%s/%s failed", project, flag, env), err.Error())
					return
				}
			}
		}
	}
	if err := r.client.ToggleFlag(ctx, project, flag, env, false); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError(fmt.Sprintf("Disabling flag %s/%s/%s on destroy failed", project, flag, env), err.Error())
	}
}

func (r *flagEnvironmentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts, err := splitImportIDTail(req.ID, 3, "<project>/<flag>/<environment>")
	if err != nil {
		resp.Diagnostics.AddError("Invalid import ID", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("flag"), parts[1])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("environment"), parts[2])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), flagEnvID(parts[0], parts[1], parts[2]))...)
}

// bucketByValidator rejects spellings the server would rewrite, which would
// otherwise fail apply with "inconsistent result": surrounding whitespace is
// trimmed and the alias "userId" is stored as "user_id".
type bucketByValidator struct{}

func (bucketByValidator) Description(context.Context) string {
	return "a non-empty attribute name of at most 255 characters, without surrounding whitespace, and not the alias `userId` (use `user_id`)"
}

func (v bucketByValidator) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (bucketByValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	val := req.ConfigValue.ValueString()
	switch {
	// The server's limit counts UTF-16 code units (.NET string length), not bytes.
	case strings.TrimSpace(val) != val || val == "" || len(utf16.Encode([]rune(val))) > 255:
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid bucket_by",
			"bucket_by must be a non-empty attribute name of at most 255 characters with no leading or trailing whitespace.")
	case val == "userId":
		resp.Diagnostics.AddAttributeError(req.Path, "Use user_id instead of userId",
			"The API stores the alias userId as user_id, so it would read back changed. Write bucket_by = \"user_id\".")
	}
}

// ValidateConfig rejects bucket_by on a rule with no percentage rollout: such a
// rule never hashes and the server stores user_id, so any other value would
// never stick and show a diff on every plan. Unknown values and wholly unknown
// rules are skipped.
func (r *flagEnvironmentResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var rules types.List
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("rules"), &rules)...)
	if resp.Diagnostics.HasError() || rules.IsNull() || rules.IsUnknown() {
		return
	}
	// Per element, so a wholly unknown rule (e.g. rules = [var.rule] during
	// validate) is skipped instead of failing ElementsAs into []ruleModel.
	for i, e := range rules.Elements() {
		if e.IsNull() || e.IsUnknown() {
			continue
		}
		obj, ok := e.(types.Object)
		if !ok {
			continue
		}
		var m ruleModel
		resp.Diagnostics.Append(obj.As(ctx, &m, basetypes.ObjectAsOptions{})...)
		if resp.Diagnostics.HasError() {
			return
		}
		if m.BucketBy.IsNull() || m.BucketBy.IsUnknown() || !m.RolloutPercentage.IsNull() || m.RolloutPercentage.IsUnknown() {
			continue
		}
		if m.BucketBy.ValueString() == "user_id" {
			continue
		}
		resp.Diagnostics.AddAttributeError(path.Root("rules").AtListIndex(i).AtName("bucket_by"),
			"bucket_by only applies to percentage-rollout rules",
			"This rule has no rollout_percentage, so it never hashes and the API always stores user_id. Set rollout_percentage or remove bucket_by.")
	}
}
