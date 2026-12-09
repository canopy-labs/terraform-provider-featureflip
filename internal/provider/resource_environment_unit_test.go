package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

// envAPI records the JSON body of each environment write and answers reads
// with the critical settings it was given.
func envAPI(t *testing.T, changeReason, confirmation bool) (*client.Client, map[string]map[string]any) {
	t.Helper()
	return envAPIWith(t, map[string]any{"requireChangeReason": changeReason, "requireConfirmation": confirmation})
}

// envAPIWith is envAPI with the response fields given, layered over a plain
// environment.
func envAPIWith(t *testing.T, fields map[string]any) (*client.Client, map[string]map[string]any) {
	t.Helper()
	bodies := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("%s body: %v", r.Method, err)
			}
			bodies[r.Method] = body
		}
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		out := map[string]any{"id": "env-id", "key": "production", "name": "Production", "color": nil, "sortOrder": 0}
		for k, v := range fields {
			out[k] = v
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	c, err := client.New(srv.URL, "ffs_test", "acme", "test")
	if err != nil {
		t.Fatal(err)
	}
	return c, bodies
}

func baseEnvironment() environmentModel {
	return environmentModel{
		ID:                  types.StringValue("env-id"),
		Project:             types.StringValue("p"),
		Key:                 types.StringValue("production"),
		Name:                types.StringValue("Production"),
		Color:               types.StringNull(),
		SortOrder:           types.Int64Value(0),
		RequireChangeReason: types.BoolNull(),
		RequireConfirmation: types.BoolNull(),
		RequireApproval:     types.BoolNull(),
		RequiredApprovals:   types.Int64Null(),
		MinApproverRole:     types.StringNull(),
		MinBypassRole:       types.StringNull(),
	}
}

// Omitting a critical setting must send null (false on create, unchanged on
// update), never the value the plan carried from state: resending a carried
// true is harmless, but resending a stale one would overwrite a dashboard edit.
func TestEnvironmentUpdateSendsOnlyConfiguredCriticalSettings(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		cfgReason, cfgConfirm   types.Bool
		wantReason, wantConfirm any
	}{
		{"both omitted", types.BoolNull(), types.BoolNull(), nil, nil},
		{"reason on, confirmation omitted", types.BoolValue(true), types.BoolNull(), true, nil},
		{"both off", types.BoolValue(false), types.BoolValue(false), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, bodies := envAPI(t, true, true)
			r := &environmentResource{resourceWithClient{client: c}}
			s := resourceSchema(t, r)

			state := baseEnvironment()
			state.RequireChangeReason, state.RequireConfirmation = types.BoolValue(true), types.BoolValue(true)
			cfg := baseEnvironment()
			cfg.ID = types.StringUnknown()
			cfg.Name = types.StringValue("Prod")
			cfg.RequireChangeReason, cfg.RequireConfirmation = tc.cfgReason, tc.cfgConfirm
			plan := cfg
			plan.ID = state.ID
			// UseStateForUnknown carries an omitted setting from state.
			if tc.cfgReason.IsNull() {
				plan.RequireChangeReason = state.RequireChangeReason
			}
			if tc.cfgConfirm.IsNull() {
				plan.RequireConfirmation = state.RequireConfirmation
			}

			req := resource.UpdateRequest{Plan: testPlan(t, s, plan), Config: testConfig(t, s, cfg), State: testState(t, s, state)}
			resp := resource.UpdateResponse{State: testState(t, s, state)}
			r.Update(context.Background(), req, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}

			put := bodies[http.MethodPut]
			if put["requireChangeReason"] != tc.wantReason || put["requireConfirmation"] != tc.wantConfirm {
				t.Errorf("PUT sent requireChangeReason=%v requireConfirmation=%v, want %v and %v",
					put["requireChangeReason"], put["requireConfirmation"], tc.wantReason, tc.wantConfirm)
			}
			var got environmentModel
			resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
			if !got.RequireChangeReason.ValueBool() || !got.RequireConfirmation.ValueBool() {
				t.Errorf("state after update = %v/%v, want the re-read true/true", got.RequireChangeReason, got.RequireConfirmation)
			}
		})
	}
}

func TestEnvironmentCreateLeavesOmittedCriticalSettingsToTheAPI(t *testing.T) {
	c, bodies := envAPI(t, false, true)
	r := &environmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)

	plan := baseEnvironment()
	plan.ID = types.StringUnknown()
	plan.RequireChangeReason = types.BoolUnknown() // omitted: Computed, unknown until apply
	plan.RequireConfirmation = types.BoolValue(true)

	req := resource.CreateRequest{Plan: testPlan(t, s, plan), Config: testConfig(t, s, plan)}
	resp := resource.CreateResponse{State: tfsdkStateNull(s)}
	r.Create(context.Background(), req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}

	post := bodies[http.MethodPost]
	if v, ok := post["requireChangeReason"]; !ok || v != nil {
		t.Errorf("POST requireChangeReason = %v (present %v), want null", v, ok)
	}
	if post["requireConfirmation"] != true {
		t.Errorf("POST requireConfirmation = %v, want true", post["requireConfirmation"])
	}
	var got environmentModel
	resp.Diagnostics.Append(resp.State.Get(context.Background(), &got)...)
	if got.RequireChangeReason.IsUnknown() || got.RequireChangeReason.ValueBool() {
		t.Errorf("state require_change_reason = %v, want the API's false", got.RequireChangeReason)
	}
}

// The approval settings follow the critical settings' rule: only what the
// config sets is sent, because an omitted one is carried in the plan from state
// and resending it would overwrite a dashboard edit. "nobody" is the one value
// with no API counterpart: it becomes clearMinBypassRole, never a role string.
func TestEnvironmentUpdateSendsOnlyConfiguredApprovalSettings(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  func(*environmentModel)
		want map[string]any
	}{
		{"all omitted", func(*environmentModel) {},
			map[string]any{"requireApproval": nil, "requiredApprovals": nil, "minApproverRole": nil, "minBypassRole": nil}},
		{"armed with two approvals", func(m *environmentModel) {
			m.RequireApproval, m.RequiredApprovals = types.BoolValue(true), types.Int64Value(2)
			m.MinApproverRole, m.MinBypassRole = types.StringValue("Admin"), types.StringValue("Owner")
		}, map[string]any{"requireApproval": true, "requiredApprovals": float64(2), "minApproverRole": "Admin", "minBypassRole": "Owner"}},
		{"nobody may bypass", func(m *environmentModel) { m.MinBypassRole = types.StringValue("nobody") },
			map[string]any{"minBypassRole": nil, "clearMinBypassRole": true}},
		{"approval off", func(m *environmentModel) { m.RequireApproval = types.BoolValue(false) },
			map[string]any{"requireApproval": false, "requiredApprovals": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, bodies := envAPIWith(t, map[string]any{
				"requireApproval": true, "requiredApprovals": 3, "minApproverRole": "Admin", "minBypassRole": "Owner",
			})
			r := &environmentResource{resourceWithClient{client: c}}
			s := resourceSchema(t, r)

			state := baseEnvironment()
			state.RequireApproval, state.RequiredApprovals = types.BoolValue(true), types.Int64Value(3)
			state.MinApproverRole, state.MinBypassRole = types.StringValue("Admin"), types.StringValue("Owner")
			cfg := baseEnvironment()
			cfg.ID = types.StringUnknown()
			cfg.Name = types.StringValue("Prod")
			tc.cfg(&cfg)
			plan := cfg
			plan.ID = state.ID
			// UseStateForUnknown carries an omitted setting from state.
			if cfg.RequireApproval.IsNull() {
				plan.RequireApproval = state.RequireApproval
			}
			if cfg.RequiredApprovals.IsNull() {
				plan.RequiredApprovals = state.RequiredApprovals
			}
			if cfg.MinApproverRole.IsNull() {
				plan.MinApproverRole = state.MinApproverRole
			}
			if cfg.MinBypassRole.IsNull() {
				plan.MinBypassRole = state.MinBypassRole
			}

			req := resource.UpdateRequest{Plan: testPlan(t, s, plan), Config: testConfig(t, s, cfg), State: testState(t, s, state)}
			resp := resource.UpdateResponse{State: testState(t, s, state)}
			r.Update(context.Background(), req, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}
			put := bodies[http.MethodPut]
			for k, want := range tc.want {
				if got, ok := put[k]; want == nil && (ok && got != nil) || want != nil && got != want {
					t.Errorf("PUT %s = %v (present %v), want %v", k, got, ok, want)
				}
			}
			if _, bad := put["minBypassRole"]; bad && put["minBypassRole"] == "nobody" {
				t.Error(`PUT sent the literal "nobody" as a role`)
			}
		})
	}
}

func TestEnvironmentReadMapsNoBypassRoleToNobody(t *testing.T) {
	m := environmentToModel("p", &client.Environment{
		ID: "e", Key: "production", Name: "Production",
		RequireApproval: true, RequiredApprovals: 2, MinApproverRole: "Admin", MinBypassRole: nil,
	})
	if m.MinBypassRole.ValueString() != "nobody" || m.RequiredApprovals.ValueInt64() != 2 ||
		!m.RequireApproval.ValueBool() || m.MinApproverRole.ValueString() != "Admin" {
		t.Errorf("model = %+v, want nobody/2/true/Admin", m)
	}
	role := "Owner"
	m = environmentToModel("p", &client.Environment{ID: "e", Key: "k", Name: "n", MinBypassRole: &role})
	if m.MinBypassRole.ValueString() != "Owner" {
		t.Errorf("min_bypass_role = %v, want Owner", m.MinBypassRole)
	}
}

func TestEnvironmentApprovalSettingsAreValidated(t *testing.T) {
	var resp resource.SchemaResponse
	(&environmentResource{}).Schema(context.Background(), resource.SchemaRequest{}, &resp)
	count := resp.Schema.Attributes["required_approvals"].(schema.Int64Attribute)
	for n, wantErr := range map[int64]bool{0: true, 1: false, 5: false, 6: true} {
		var v validator.Int64Response
		for _, val := range count.Validators {
			val.ValidateInt64(context.Background(), validator.Int64Request{ConfigValue: types.Int64Value(n)}, &v)
		}
		if v.Diagnostics.HasError() != wantErr {
			t.Errorf("required_approvals = %d: error %v, want %v", n, v.Diagnostics.HasError(), wantErr)
		}
	}
	for _, attr := range []string{"min_approver_role", "min_bypass_role"} {
		a := resp.Schema.Attributes[attr].(schema.StringAttribute)
		for role, wantErr := range map[string]bool{"Owner": false, "Viewer": false, "owner": true, "": true, "nobody": attr == "min_approver_role"} {
			var v validator.StringResponse
			for _, val := range a.Validators {
				val.ValidateString(context.Background(), validator.StringRequest{ConfigValue: types.StringValue(role)}, &v)
			}
			if v.Diagnostics.HasError() != wantErr {
				t.Errorf("%s = %q: error %v, want %v", attr, role, v.Diagnostics.HasError(), wantErr)
			}
		}
	}
}
