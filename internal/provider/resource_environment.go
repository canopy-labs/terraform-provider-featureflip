package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64default"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

type environmentResource struct{ resourceWithClient }

var (
	_ resource.Resource                = (*environmentResource)(nil)
	_ resource.ResourceWithConfigure   = (*environmentResource)(nil)
	_ resource.ResourceWithImportState = (*environmentResource)(nil)
)

func newEnvironmentResource() resource.Resource { return &environmentResource{} }

type environmentModel struct {
	ID                  types.String `tfsdk:"id"`
	Project             types.String `tfsdk:"project"`
	Key                 types.String `tfsdk:"key"`
	Name                types.String `tfsdk:"name"`
	Color               types.String `tfsdk:"color"`
	SortOrder           types.Int64  `tfsdk:"sort_order"`
	RequireChangeReason types.Bool   `tfsdk:"require_change_reason"`
	RequireConfirmation types.Bool   `tfsdk:"require_confirmation"`
	RequireApproval     types.Bool   `tfsdk:"require_approval"`
	RequiredApprovals   types.Int64  `tfsdk:"required_approvals"`
	MinApproverRole     types.String `tfsdk:"min_approver_role"`
	MinBypassRole       types.String `tfsdk:"min_bypass_role"`
}

// noBypassRole is min_bypass_role's spelling of "no role may skip approval".
// The API says it with a null role (read) and clearMinBypassRole (write), and
// Terraform cannot tell an explicit null from an omitted attribute, so the
// resource needs a value of its own.
const noBypassRole = "nobody"

var approvalRoles = []string{"Owner", "Admin", "Member", "Viewer"}

func (r *environmentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_environment"
}

func (r *environmentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "An environment within a Featureflip project. Import with `<project>/<key>`.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"project": schema.StringAttribute{
				Required:      true,
				Description:   "Project key.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"key": schema.StringAttribute{
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{stringvalidator.LengthAtLeast(1)},
			},
			"name":  schema.StringAttribute{Required: true},
			"color": schema.StringAttribute{Optional: true, Description: "Display color, e.g. #ff5500."},
			"sort_order": schema.Int64Attribute{
				Optional:   true,
				Computed:   true,
				Default:    int64default.StaticInt64(0),
				Validators: []validator.Int64{int64validator.Between(-2147483648, 2147483647)},
			},
			"require_change_reason": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Description: "Require a change reason on every write that changes flags in this environment, and on project-wide " +
					"writes (segments, variations, flag archive/restore/delete) in its project. Business plan and above. Writes " +
					"without one are refused, so set the provider's `change_reason` when this is true. Turning it off needs the " +
					"Admin or Owner role and a change reason. Omit to leave the value set in the dashboard unchanged.",
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"require_confirmation": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Description: "Ask dashboard users to type the environment key before a change lands. Dashboard only: the API, " +
					"and so Terraform, is not asked. Turning it off needs the Admin or Owner role and a change reason. Omit " +
					"to leave the value set in the dashboard unchanged.",
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"require_approval": schema.BoolAttribute{
				Optional: true,
				Computed: true,
				Description: "Changes to flags in this environment go through a change request that needs approval. Business plan " +
					"and above. Arming or tightening needs the Admin or Owner role. Turning it off needs the Owner role and the " +
					"provider's `change_reason`. A flag write to a protected environment is refused with `approval_required` " +
					"unless the token's role is at or above `min_bypass_role`. Omit to leave the value set in the dashboard unchanged.",
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"required_approvals": schema.Int64Attribute{
				Optional: true,
				Computed: true,
				Description: "Approvals a change request needs before it can be applied, 1 to 5. Lowering it needs the Owner role " +
					"and the provider's `change_reason`. Omit to leave the value unchanged.",
				Validators:    []validator.Int64{int64validator.Between(1, 5)},
				PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"min_approver_role": schema.StringAttribute{
				Optional:      true,
				Computed:      true,
				Description:   "Lowest role that may approve a change request: `Owner`, `Admin`, `Member` or `Viewer`. Omit to leave the value unchanged.",
				Validators:    []validator.String{stringvalidator.OneOf(approvalRoles...)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"min_bypass_role": schema.StringAttribute{
				Optional: true,
				Computed: true,
				Description: "Lowest role that may still write to this environment directly, without a change request: `Owner`, " +
					"`Admin`, `Member` or `Viewer`. `nobody` lets no role skip approval. A pipeline that manages a protected " +
					"environment needs a token whose role is at or above this. Omit to leave the value unchanged.",
				Validators:    []validator.String{stringvalidator.OneOf(append(append([]string{}, approvalRoles...), noBypassRole)...)},
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

// configuredInt64 is configuredBool for an Optional+Computed number.
func configuredInt64(v types.Int64) *int64 {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	return v.ValueInt64Pointer()
}

// configuredString is configuredBool for an Optional+Computed string.
func configuredString(v types.String) *string {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	return v.ValueStringPointer()
}

// bypassRoleForWrite splits min_bypass_role into the two request fields:
// "nobody" is clearMinBypassRole, any other configured role is minBypassRole.
func bypassRoleForWrite(v types.String) (role *string, clear bool) {
	role = configuredString(v)
	if role != nil && *role == noBypassRole {
		return nil, true
	}
	return role, false
}

// configuredBool is the value to send for an Optional+Computed setting: the
// configured one, or nil (leave it to the API) when the config omits it.
func configuredBool(v types.Bool) *bool {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	return v.ValueBoolPointer()
}

func environmentToModel(project string, e *client.Environment) environmentModel {
	return environmentModel{
		ID:                  types.StringValue(e.ID),
		Project:             types.StringValue(project),
		Key:                 types.StringValue(e.Key),
		Name:                types.StringValue(e.Name),
		Color:               types.StringPointerValue(e.Color),
		SortOrder:           types.Int64Value(e.SortOrder),
		RequireChangeReason: types.BoolValue(e.RequireChangeReason),
		RequireConfirmation: types.BoolValue(e.RequireConfirmation),
		RequireApproval:     types.BoolValue(e.RequireApproval),
		RequiredApprovals:   types.Int64Value(e.RequiredApprovals),
		MinApproverRole:     types.StringValue(e.MinApproverRole),
		MinBypassRole:       types.StringValue(bypassRoleFromRead(e.MinBypassRole)),
	}
}

func bypassRoleFromRead(role *string) string {
	if role == nil {
		return noBypassRole
	}
	return *role
}

func (r *environmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan environmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	bypass, clearBypass := bypassRoleForWrite(plan.MinBypassRole)
	e, err := r.client.CreateEnvironment(ctx, plan.Project.ValueString(), client.CreateEnvironmentRequest{
		Key:                 plan.Key.ValueString(),
		Name:                plan.Name.ValueString(),
		Color:               plan.Color.ValueStringPointer(),
		SortOrder:           plan.SortOrder.ValueInt64(),
		RequireChangeReason: configuredBool(plan.RequireChangeReason),
		RequireConfirmation: configuredBool(plan.RequireConfirmation),
		RequireApproval:     configuredBool(plan.RequireApproval),
		RequiredApprovals:   configuredInt64(plan.RequiredApprovals),
		MinApproverRole:     configuredString(plan.MinApproverRole),
		MinBypassRole:       bypass,
		ClearMinBypassRole:  clearBypass,
	})
	if err != nil {
		resp.Diagnostics.AddError(fmt.Sprintf("Creating featureflip_environment %q failed", plan.Key.ValueString()), err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, environmentToModel(plan.Project.ValueString(), e))...)
}

func (r *environmentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state environmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	m, etag, err := r.read(ctx, state.Project.ValueString(), state.ID.ValueString())
	if client.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError(fmt.Sprintf("Reading featureflip_environment %q failed", state.Key.ValueString()), err.Error())
		return
	}
	storeETag(ctx, resp.Private, privateETag, etag, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}

func (r *environmentResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, cfg environmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	project, key := plan.Project.ValueString(), plan.Key.ValueString()
	// The critical settings come from config, not the plan: an omitted one is
	// carried in the plan from state, and resending it would count as setting it.
	bypass, clearBypass := bypassRoleForWrite(cfg.MinBypassRole)
	put := func(ifMatch string) error {
		return r.client.UpdateEnvironment(ctx, project, key, client.UpdateEnvironmentRequest{
			Name:                plan.Name.ValueString(),
			Color:               plan.Color.ValueStringPointer(),
			SortOrder:           plan.SortOrder.ValueInt64(),
			RequireChangeReason: configuredBool(cfg.RequireChangeReason),
			RequireConfirmation: configuredBool(cfg.RequireConfirmation),
			RequireApproval:     configuredBool(cfg.RequireApproval),
			RequiredApprovals:   configuredInt64(cfg.RequiredApprovals),
			MinApproverRole:     configuredString(cfg.MinApproverRole),
			MinBypassRole:       bypass,
			ClearMinBypassRole:  clearBypass,
		}, client.IfMatch(ifMatch))
	}
	reread := func() (any, string, error) { return r.read(ctx, project, key) }
	ok, err := writeIfUnchanged(ctx, req, resp, "featureflip_environment", key, storedETag(ctx, req.Private, privateETag), put, reread)
	if !ok {
		return
	}
	if err != nil {
		addWriteError(&resp.Diagnostics, fmt.Sprintf("Updating featureflip_environment %q failed", key), "featureflip_environment", key, err)
		// The one write failed: state keeps what it held. (After a gateway
		// error it may have landed; the next refresh reads it.)
		keepPriorState(req, resp)
		return
	}
	m, etag, err := r.read(ctx, project, key)
	if err != nil {
		keepPlanAfterWrite(ctx, req, resp, fmt.Sprintf("Re-reading featureflip_environment %q after update failed", key), err, privateETag)
		return
	}
	storeETag(ctx, resp.Private, privateETag, etag, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}

// read is the environment as Read maps it, and its ETag.
func (r *environmentResource) read(ctx context.Context, project, key string) (environmentModel, string, error) {
	var etag string
	e, err := r.client.GetEnvironment(ctx, project, key, client.CaptureETag(&etag))
	if err != nil {
		return environmentModel{}, "", err
	}
	return environmentToModel(project, e), etag, nil
}

func (r *environmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state environmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.DeleteEnvironment(ctx, state.Project.ValueString(), state.Key.ValueString())
	if err != nil && !client.IsNotFound(err) {
		if client.HasCode(err, "LAST_ENVIRONMENT") {
			resp.Diagnostics.AddError("Cannot delete the last environment",
				"A Featureflip project must keep at least one environment. Create another environment before destroying this one.")
			return
		}
		resp.Diagnostics.AddError(fmt.Sprintf("Deleting featureflip_environment %q failed", state.Key.ValueString()), err.Error())
	}
}

func (r *environmentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts, err := splitImportIDTail(req.ID, 2, "<project>/<environment-key>")
	if err != nil {
		resp.Diagnostics.AddError("Invalid import ID", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project"), parts[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), parts[1])...)
}
