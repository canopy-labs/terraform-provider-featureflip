package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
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

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

type projectFlagPolicyResource struct{ resourceWithClient }

var (
	_ resource.Resource                   = (*projectFlagPolicyResource)(nil)
	_ resource.ResourceWithConfigure      = (*projectFlagPolicyResource)(nil)
	_ resource.ResourceWithImportState    = (*projectFlagPolicyResource)(nil)
	_ resource.ResourceWithValidateConfig = (*projectFlagPolicyResource)(nil)
)

func newProjectFlagPolicyResource() resource.Resource { return &projectFlagPolicyResource{} }

type projectFlagPolicyModel struct {
	ID                 types.String `tfsdk:"id"`
	Project            types.String `tfsdk:"project"`
	Separator          types.String `tfsdk:"separator"`
	Prefixes           types.Set    `tfsdk:"prefixes"`
	Pattern            types.String `tfsdk:"pattern"`
	PatternExample     types.String `tfsdk:"pattern_example"`
	PatternHelp        types.String `tfsdk:"pattern_help"`
	RequireDescription types.Bool   `tfsdk:"require_description"`
	RequireOwner       types.Bool   `tfsdk:"require_owner"`
	RequireExpiry      types.Bool   `tfsdk:"require_expiry"`
	RequireTags        types.Bool   `tfsdk:"require_tags"`
	AllowedTags        types.Set    `tfsdk:"allowed_tags"`
}

func (r *projectFlagPolicyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_project_flag_policy"
}

func (r *projectFlagPolicyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	// The server trims each element and drops blank ones before saving, so an
	// untrimmed or blank element would fail apply with "inconsistent result".
	nonEmpty := []validator.Set{setvalidator.ValueStringsAre(trimmedNonEmpty{})}
	resp.Schema = schema.Schema{
		Description: "The flag policy of a Featureflip project: the key convention and required metadata every new flag " +
			"must meet. A flag that breaks the policy is refused with `flag_policy_violation` when it is created. " +
			"Changing a policy needs an Admin or Owner token; key conventions (`separator`, `prefixes`, `pattern`) need " +
			"the Pro plan and required metadata the Business plan, while loosening or clearing never does. " +
			"Destroying the resource clears the policy. Import with `terraform import featureflip_project_flag_policy.example <project-key>`.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"project": schema.StringAttribute{
				Required:      true,
				Description:   "Key of the project this policy applies to (changing it replaces the resource).",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"separator": schema.StringAttribute{
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString("any"),
				Description: "Word separator flag keys must use: `any` (default), `hyphen` or `underscore`.",
				Validators:  []validator.String{stringvalidator.OneOf("any", "hyphen", "underscore")},
			},
			"prefixes": schema.SetAttribute{
				Optional:    true,
				ElementType: types.StringType,
				Description: "Prefixes a flag key must start with (any one of them). Lowercase letters and digits, with a trailing `-` or `_` allowed; at most 20.",
				Validators:  nonEmpty,
			},
			"pattern": schema.StringAttribute{
				Optional:    true,
				Description: "Regular expression a flag key must fully match. Needs `pattern_example` and `pattern_help`.",
			},
			"pattern_example": schema.StringAttribute{
				Optional:    true,
				Description: "A key that passes the policy, shown to users whose key is refused. Required with `pattern`.",
			},
			"pattern_help": schema.StringAttribute{
				Optional:    true,
				Description: "A short description of the pattern (at most 300 characters). Required with `pattern`.",
			},
			"require_description": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				Description: "Require a description when a flag is created.",
			},
			"require_owner": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				Description: "Require an owner when a flag is created.",
			},
			"require_expiry": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				Description: "Require an expiry date, or a permanent flag, when a flag is created.",
			},
			"require_tags": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				Description: "Require at least one tag when a flag is created.",
			},
			"allowed_tags": schema.SetAttribute{
				Optional:    true,
				ElementType: types.StringType,
				Description: "Tags flags may carry. When set, any other tag is refused; at most 100. Omit for no restriction.",
				Validators:  nonEmpty,
			},
		},
	}
}

var separatorWire = map[string]string{"any": "Any", "hyphen": "Hyphen", "underscore": "Underscore"}

func setToStrings(s types.Set) []string {
	if s.IsNull() || s.IsUnknown() {
		return nil
	}
	out := make([]string, 0, len(s.Elements()))
	for _, e := range s.Elements() {
		out = append(out, e.(types.String).ValueString())
	}
	return out
}

func stringsToSet(vals []string) types.Set {
	elems := make([]attr.Value, 0, len(vals))
	for _, v := range vals {
		elems = append(elems, types.StringValue(v))
	}
	return types.SetValueMust(types.StringType, elems)
}

func (m projectFlagPolicyModel) toAPI() client.FlagPolicy {
	p := client.FlagPolicy{
		Separator:          separatorWire[m.Separator.ValueString()],
		Prefixes:           setToStrings(m.Prefixes),
		Pattern:            m.Pattern.ValueStringPointer(),
		PatternExample:     m.PatternExample.ValueStringPointer(),
		PatternHelp:        m.PatternHelp.ValueStringPointer(),
		RequireDescription: m.RequireDescription.ValueBool(),
		RequireOwner:       m.RequireOwner.ValueBool(),
		RequireExpiry:      m.RequireExpiry.ValueBool(),
		RequireTags:        m.RequireTags.ValueBool(),
	}
	if p.Separator == "" {
		p.Separator = "Any"
	}
	if !m.AllowedTags.IsNull() && !m.AllowedTags.IsUnknown() {
		p.AllowedTags = setToStrings(m.AllowedTags)
	}
	return p
}

// keepStr maps an API string onto state. The API reports an unset string as
// null (or drops it entirely, as it does for example/help without a pattern),
// so "" in the API is read as whatever the prior value was when that is null
// or "" too, to avoid manufacturing drift.
func keepStr(api *string, prior types.String) types.String {
	if api == nil || *api == "" {
		if !prior.IsNull() && !prior.IsUnknown() && prior.ValueString() == "" {
			return prior
		}
		return types.StringNull()
	}
	return types.StringValue(*api)
}

// keepSet maps an API list onto state. The API canonicalizes lists (trimmed,
// de-duplicated, an empty allowed-tags list becomes none), so an empty API
// list reads as null unless the prior value was an explicit empty set.
func keepSet(api []string, prior types.Set) types.Set {
	if len(api) == 0 {
		if !prior.IsNull() && !prior.IsUnknown() && len(prior.Elements()) == 0 {
			return prior
		}
		return types.SetNull(types.StringType)
	}
	return stringsToSet(api)
}

// flagPolicyToModel converts an API policy to state, using prior (plan or
// previous state) for the null-vs-empty guards.
func flagPolicyToModel(project string, p *client.FlagPolicy, prior projectFlagPolicyModel) projectFlagPolicyModel {
	return projectFlagPolicyModel{
		ID:                 types.StringValue(project),
		Project:            types.StringValue(project),
		Separator:          types.StringValue(strings.ToLower(p.Separator)),
		Prefixes:           keepSet(p.Prefixes, prior.Prefixes),
		Pattern:            keepStr(p.Pattern, prior.Pattern),
		PatternExample:     keepStr(p.PatternExample, prior.PatternExample),
		PatternHelp:        keepStr(p.PatternHelp, prior.PatternHelp),
		RequireDescription: types.BoolValue(p.RequireDescription),
		RequireOwner:       types.BoolValue(p.RequireOwner),
		RequireExpiry:      types.BoolValue(p.RequireExpiry),
		RequireTags:        types.BoolValue(p.RequireTags),
		AllowedTags:        keepSet(p.AllowedTags, prior.AllowedTags),
	}
}

// write PUTs the planned policy, then re-GETs it so state is what the server stored.
func (r *projectFlagPolicyResource) write(ctx context.Context, plan projectFlagPolicyModel, verb string, diags *diag.Diagnostics) *projectFlagPolicyModel {
	project := plan.Project.ValueString()
	if err := r.client.SetFlagPolicy(ctx, project, plan.toAPI()); err != nil {
		diags.AddError(fmt.Sprintf("%s featureflip_project_flag_policy for project %q failed", verb, project), err.Error())
		return nil
	}
	p, err := r.client.GetFlagPolicy(ctx, project)
	if err != nil {
		diags.AddError(fmt.Sprintf("Re-reading featureflip_project_flag_policy for project %q after %s failed", project, strings.ToLower(verb)), err.Error())
		return nil
	}
	m := flagPolicyToModel(project, p, plan)
	return &m
}

func (r *projectFlagPolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan projectFlagPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if m := r.write(ctx, plan, "Creating", &resp.Diagnostics); m != nil {
		resp.Diagnostics.Append(resp.State.Set(ctx, *m)...)
	}
}

func (r *projectFlagPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan projectFlagPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if m := r.write(ctx, plan, "Updating", &resp.Diagnostics); m != nil {
		resp.Diagnostics.Append(resp.State.Set(ctx, *m)...)
	}
}

func (r *projectFlagPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state projectFlagPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	project := state.Project.ValueString()
	p, err := r.client.GetFlagPolicy(ctx, project)
	if client.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError(fmt.Sprintf("Reading featureflip_project_flag_policy for project %q failed", project), err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, flagPolicyToModel(project, p, state))...)
}

// Delete clears the policy: a PUT with every rule off (separator Any, no
// prefixes, no pattern, every require flag false, no allowed-tags list).
func (r *projectFlagPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state projectFlagPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	project := state.Project.ValueString()
	if err := r.client.SetFlagPolicy(ctx, project, client.ClearedFlagPolicy()); err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError(fmt.Sprintf("Clearing featureflip_project_flag_policy for project %q failed", project), err.Error())
	}
}

func (r *projectFlagPolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// ValidateConfig rejects pattern companions without a pattern (the server drops
// them, which would read back as drift) and a pattern without both companions
// (the server refuses it). Unknown values are skipped. Prefixes and pattern are
// not mutually exclusive on the server, so they are not checked against each other.
func (r *projectFlagPolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg projectFlagPolicyModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || cfg.Pattern.IsUnknown() {
		return
	}
	hasPattern := !cfg.Pattern.IsNull() && cfg.Pattern.ValueString() != ""
	for _, c := range []struct {
		name string
		v    types.String
	}{{"pattern_example", cfg.PatternExample}, {"pattern_help", cfg.PatternHelp}} {
		if c.v.IsUnknown() {
			continue
		}
		set := !c.v.IsNull() && c.v.ValueString() != ""
		if set && !hasPattern {
			resp.Diagnostics.AddAttributeError(path.Root(c.name), "Missing pattern",
				c.name+" only applies with pattern; the API discards it otherwise. Set pattern, or remove "+c.name+".")
		}
		if !set && hasPattern {
			resp.Diagnostics.AddAttributeError(path.Root(c.name), "Missing "+c.name,
				"A key pattern needs both pattern_example (a key that passes) and pattern_help (a short description).")
		}
	}
}

// trimmedNonEmpty refuses empty strings and strings with leading or trailing
// whitespace (Unicode, matching .NET's string.Trim), which the server would
// silently rewrite.
type trimmedNonEmpty struct{}

func (trimmedNonEmpty) Description(context.Context) string {
	return "must be non-empty with no leading or trailing whitespace"
}

func (v trimmedNonEmpty) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (trimmedNonEmpty) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	val := req.ConfigValue.ValueString()
	if val == "" || strings.TrimSpace(val) != val {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid value",
			fmt.Sprintf("%q must be non-empty with no leading or trailing whitespace: the API trims it, so it would read back changed.", val))
	}
}
