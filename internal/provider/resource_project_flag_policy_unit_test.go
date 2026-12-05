package provider

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

const policyPath = "/projects/web/flag-policy"

func apiPolicy(over map[string]any) map[string]any {
	m := map[string]any{
		"separator": "Any", "prefixes": []string{}, "pattern": nil, "patternExample": nil, "patternHelp": nil,
		"requireDescription": false, "requireOwner": false, "requireExpiry": false, "requireTags": false, "allowedTags": nil,
	}
	for k, v := range over {
		m[k] = v
	}
	return m
}

func planPolicy() projectFlagPolicyModel {
	return projectFlagPolicyModel{
		ID:        types.StringUnknown(),
		Project:   types.StringValue("web"),
		Separator: types.StringValue("hyphen"),
		Prefixes:  stringsToSet([]string{"web-", "ops-"}),
		Pattern:   types.StringNull(), PatternExample: types.StringNull(), PatternHelp: types.StringNull(),
		RequireDescription: types.BoolValue(true), RequireOwner: types.BoolValue(false),
		RequireExpiry: types.BoolValue(false), RequireTags: types.BoolValue(false),
		AllowedTags: types.SetNull(types.StringType),
	}
}

func runPolicyCreate(t *testing.T, routes map[string]func(w http.ResponseWriter), plan projectFlagPolicyModel) (*fakeAPI, projectFlagPolicyModel, resource.CreateResponse) {
	t.Helper()
	f, c := newFakeAPI(t, routes)
	r := &projectFlagPolicyResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	resp := resource.CreateResponse{State: tfsdkStateNull(s)}
	r.Create(context.Background(), resource.CreateRequest{Plan: testPlan(t, s, plan), Config: testConfig(t, s, plan)}, &resp)
	var got projectFlagPolicyModel
	if !resp.Diagnostics.HasError() {
		if d := resp.State.Get(context.Background(), &got); d.HasError() {
			t.Fatal(d)
		}
	}
	return f, got, resp
}

func TestFlagPolicyCreatePutsThenRereads(t *testing.T) {
	f, got, resp := runPolicyCreate(t, map[string]func(w http.ResponseWriter){
		"PUT " + policyPath: replyStatus(204),
		"GET " + policyPath: replyJSON(200, apiPolicy(map[string]any{
			"separator": "Hyphen", "prefixes": []string{"ops-", "web-"}, "requireDescription": true,
		})),
	}, planPolicy())
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if !slices.Equal(f.calls, []string{"PUT " + policyPath, "GET " + policyPath}) {
		t.Errorf("calls = %v", f.calls)
	}
	body := jsonBody(t, f.bodies["PUT "+policyPath])
	if body["separator"] != "Hyphen" || body["requireDescription"] != true || len(body["prefixes"].([]any)) != 2 || body["allowedTags"] != nil {
		t.Errorf("body = %s", f.bodies["PUT "+policyPath])
	}
	if got.ID.ValueString() != "web" || got.Separator.ValueString() != "hyphen" || len(got.Prefixes.Elements()) != 2 ||
		!got.Pattern.IsNull() || !got.AllowedTags.IsNull() || !got.RequireDescription.ValueBool() {
		t.Errorf("state = %+v", got)
	}
}

// A policy with nothing set reads back as the API's all-off shape; null
// attributes must stay null so the plan after apply is empty.
func TestFlagPolicyReadAllOffKeepsUnsetAttributesNull(t *testing.T) {
	f, c := newFakeAPI(t, map[string]func(w http.ResponseWriter){"GET " + policyPath: replyJSON(200, apiPolicy(nil))})
	_ = f
	r := &projectFlagPolicyResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	state := planPolicy()
	state.ID, state.Separator, state.Prefixes, state.RequireDescription = types.StringValue("web"), types.StringValue("any"), types.SetNull(types.StringType), types.BoolValue(false)
	resp := resource.ReadResponse{State: testState(t, s, state)}
	r.Read(context.Background(), resource.ReadRequest{State: testState(t, s, state)}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	var got projectFlagPolicyModel
	resp.State.Get(context.Background(), &got)
	if !got.Prefixes.IsNull() || !got.AllowedTags.IsNull() || !got.Pattern.IsNull() || !got.PatternExample.IsNull() || !got.PatternHelp.IsNull() ||
		got.Separator.ValueString() != "any" {
		t.Errorf("state = %+v", got)
	}
}

func TestFlagPolicyReadKeepsExplicitEmptyPrefixes(t *testing.T) {
	prior := planPolicy()
	prior.Prefixes = stringsToSet(nil)
	m := flagPolicyToModel("web", &clientPolicyAllOff, prior)
	if m.Prefixes.IsNull() {
		t.Error("explicit empty prefixes became null: drift")
	}
}

func TestFlagPolicyRead404RemovesResource(t *testing.T) {
	_, c := newFakeAPI(t, map[string]func(w http.ResponseWriter){"GET " + policyPath: replyJSON(404, map[string]any{"error": "not_found", "message": "gone"})})
	r := &projectFlagPolicyResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	state := planPolicy()
	state.ID = types.StringValue("web")
	resp := resource.ReadResponse{State: testState(t, s, state)}
	r.Read(context.Background(), resource.ReadRequest{State: testState(t, s, state)}, &resp)
	if resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() {
		t.Errorf("diags %v, state null=%v", resp.Diagnostics, resp.State.Raw.IsNull())
	}
}

func TestFlagPolicyDeleteSendsAllOffAndToleratesNotFound(t *testing.T) {
	for _, status := range []int{204, 404} {
		route := "PUT " + policyPath
		var h func(w http.ResponseWriter) = replyStatus(204)
		if status == 404 {
			h = replyJSON(404, map[string]any{"error": "not_found", "message": "gone"})
		}
		f, c := newFakeAPI(t, map[string]func(w http.ResponseWriter){route: h})
		r := &projectFlagPolicyResource{resourceWithClient{client: c}}
		s := resourceSchema(t, r)
		state := planPolicy()
		state.ID = types.StringValue("web")
		resp := resource.DeleteResponse{State: testState(t, s, state)}
		r.Delete(context.Background(), resource.DeleteRequest{State: testState(t, s, state)}, &resp)
		if resp.Diagnostics.HasError() {
			t.Fatalf("status %d: %v", status, resp.Diagnostics)
		}
		body := jsonBody(t, f.bodies[route])
		if body["separator"] != "Any" || len(body["prefixes"].([]any)) != 0 || body["requireDescription"] != false ||
			body["requireOwner"] != false || body["requireExpiry"] != false || body["requireTags"] != false ||
			body["allowedTags"] != nil || body["pattern"] != nil {
			t.Errorf("delete body = %s", f.bodies[route])
		}
	}
}

// 403 (role) and 400 plan-gated refusals reach the user verbatim.
func TestFlagPolicyCreateSurfacesAPIErrors(t *testing.T) {
	cases := map[string]struct {
		status int
		body   map[string]any
		want   string
	}{
		"forbidden": {403, map[string]any{"error": "forbidden", "message": "Only an Admin or Owner can change a project's flag policy."}, "Only an Admin or Owner can change a project's flag policy."},
		"plan":      {400, map[string]any{"error": "bad_request", "message": "plan_feature_unavailable: Flag key conventions are available on the Pro plan and above."}, "Flag key conventions are available on the Pro plan and above."},
		"invalid":   {400, map[string]any{"error": "validation_failed", "message": "One or more fields are invalid.", "fields": map[string][]string{"policy": {"The key pattern is not a valid regular expression."}}}, "The key pattern is not a valid regular expression."},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, _, resp := runPolicyCreate(t, map[string]func(w http.ResponseWriter){"PUT " + policyPath: replyJSON(tc.status, tc.body)}, planPolicy())
			if !resp.Diagnostics.HasError() {
				t.Fatal("expected an error")
			}
			if d := resp.Diagnostics[0].Detail(); !strings.Contains(d, tc.want) {
				t.Errorf("detail %q lacks %q", d, tc.want)
			}
			if slices.Contains(f.calls, "GET "+policyPath) {
				t.Error("re-read after a failed write")
			}
		})
	}
}

var clientPolicyAllOff = client.FlagPolicy{Separator: "Any", Prefixes: []string{}}

func TestFlagPolicyValidateConfigPatternCompanions(t *testing.T) {
	str, null, unk := types.StringValue, types.StringNull(), types.StringUnknown()
	cases := []struct {
		name              string
		pattern, ex, help types.String
		wantErrs          int
	}{
		{"none", null, null, null, 0},
		{"full", str("a-.*"), str("a-x"), str("help"), 0},
		{"example without pattern", null, str("a-x"), null, 1},
		{"help without pattern", null, null, str("h"), 1},
		{"pattern without companions", str("a-.*"), null, null, 2},
		{"unknown pattern skipped", unk, str("a-x"), null, 0},
		{"unknown example skipped", str("a"), unk, str("h"), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &projectFlagPolicyResource{}
			s := resourceSchema(t, r)
			m := planPolicy()
			m.Pattern, m.PatternExample, m.PatternHelp = tc.pattern, tc.ex, tc.help
			resp := resource.ValidateConfigResponse{}
			r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{Config: testConfig(t, s, m)}, &resp)
			if got := resp.Diagnostics.ErrorsCount(); got != tc.wantErrs {
				t.Errorf("errors = %d, want %d: %v", got, tc.wantErrs, resp.Diagnostics)
			}
		})
	}
}

// The server trims prefixes/allowed_tags elements and drops blank ones, so an
// untrimmed or blank element would save and then fail apply as an
// inconsistent result. The schema must refuse it up front.
func TestFlagPolicySetElementsMustBeTrimmed(t *testing.T) {
	s := resourceSchema(t, &projectFlagPolicyResource{})
	for _, attrName := range []string{"prefixes", "allowed_tags"} {
		vals := s.Attributes[attrName].(schema.SetAttribute).Validators
		for val, wantErr := range map[string]bool{"web-": false, "beta": false, "beta ": true, " web-": true, "\tx": true, "": true, " ": true} {
			set := types.SetValueMust(types.StringType, []attr.Value{types.StringValue(val)})
			resp := validator.SetResponse{}
			for _, v := range vals {
				v.ValidateSet(context.Background(), validator.SetRequest{Path: path.Root(attrName), ConfigValue: set}, &resp)
			}
			if resp.Diagnostics.HasError() != wantErr {
				t.Errorf("%s %q: error = %v, want %v", attrName, val, resp.Diagnostics.HasError(), wantErr)
			}
		}
	}
}
