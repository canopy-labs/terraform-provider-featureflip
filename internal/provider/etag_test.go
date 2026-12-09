package provider

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/canopy-labs/terraform-provider-featureflip/internal/client"
)

// newPrivate gives a request or response the private state the framework
// would: its type is internal to the framework, so it can only be inferred.
func newPrivate[T any](p **T) { *p = new(T) }

// seedPrivate allocates *p and keeps the given ETags in it (key, value pairs).
func seedPrivate[T any, P interface {
	*T
	providerData[T]
}](t *testing.T, p *P, kv ...string) {
	t.Helper()
	*p = P(new(T))
	var diags diag.Diagnostics
	for i := 0; i < len(kv); i += 2 {
		storeETag(context.Background(), *p, kv[i], kv[i+1], &diags)
	}
	if diags.HasError() {
		t.Fatal(diags)
	}
}

// etagSequence answers each call with the next ETag in turn (the last one
// repeats), so a test can tell which read an ETag came from.
func etagSequence(body any, etags ...string) func(w http.ResponseWriter) {
	n := 0
	return func(w http.ResponseWriter) {
		etag := etags[min(n, len(etags)-1)]
		n++
		withETag(etag, replyJSON(http.StatusOK, body))(w)
	}
}

func replyPreconditionFailed(w http.ResponseWriter) {
	replyJSON(http.StatusPreconditionFailed, map[string]any{
		"error": "precondition_failed", "message": "The resource changed since the ETag you sent. GET it again, then retry with the new ETag.",
	})(w)
}

// planResponse is the response the framework hands Update: its state starts
// as the plan, so an Update that fails without setting it records the plan.
func planResponse(s schema.Schema, req resource.UpdateRequest) resource.UpdateResponse {
	return resource.UpdateResponse{State: tfsdk.State{Schema: s, Raw: req.Plan.Raw.Copy()}, Private: req.Private}
}

func replyServerError(w http.ResponseWriter) {
	replyJSON(http.StatusInternalServerError, map[string]any{"error": "boom", "message": "boom"})(w)
}

// requireNoWrites checks only GETs were sent.
func requireNoWrites(t *testing.T, api *fakeAPI) {
	t.Helper()
	for _, call := range api.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Errorf("wrote %s: nothing may be written", call)
		}
	}
}

// requireConcurrencyError checks for the conflict diagnostic; changed, when
// given, is the list of attributes it must name.
func requireConcurrencyError(t *testing.T, diags diag.Diagnostics, want, changed string) {
	t.Helper()
	if !diags.HasError() {
		t.Fatal("want an error diagnostic")
	}
	e := diags.Errors()[0]
	if e.Summary() != want+" changed in Featureflip since Terraform last read it" {
		t.Errorf("summary = %q", e.Summary())
	}
	if !strings.Contains(e.Detail(), "Run terraform plan again") {
		t.Errorf("detail should tell the user to re-plan: %q", e.Detail())
	}
	if changed != "" && !strings.Contains(e.Detail(), "Changed: "+changed+".") {
		t.Errorf("detail should name the changed attributes %q: %q", changed, e.Detail())
	}
}

const envRoute = "/projects/p/environments/production"

func apiEnvironment() map[string]any {
	return map[string]any{
		"id": "env-id", "key": "production", "name": "Production", "color": nil, "sortOrder": 0,
		"requireChangeReason": false, "requireConfirmation": false,
		"requireApproval": false, "requiredApprovals": 1, "minApproverRole": "Admin", "minBypassRole": "Admin",
	}
}

func environmentState() environmentModel {
	m := baseEnvironment()
	m.ID = types.StringValue("production")
	m.RequireApproval, m.RequiredApprovals = types.BoolValue(false), types.Int64Value(1)
	m.MinApproverRole, m.MinBypassRole = types.StringValue("Admin"), types.StringValue("Admin")
	return m
}

// Read keeps the ETag it read; Update sends it as If-Match and keeps the one
// of its re-read.
func TestEnvironmentReadKeepsETagAndUpdateSendsIt(t *testing.T) {
	ctx := context.Background()
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"GET " + envRoute: etagSequence(apiEnvironment(), `"e1"`, `"e2"`),
		"PUT " + envRoute: replyStatus(http.StatusNoContent),
	})
	r := &environmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)

	readResp := resource.ReadResponse{State: testState(t, s, environmentState())}
	newPrivate(&readResp.Private)
	r.Read(ctx, resource.ReadRequest{State: testState(t, s, environmentState())}, &readResp)
	if readResp.Diagnostics.HasError() {
		t.Fatal(readResp.Diagnostics)
	}
	if got := storedETag(ctx, readResp.Private, privateETag); got != `"e1"` {
		t.Fatalf("Read kept ETag %q, want \"e1\"", got)
	}

	plan := environmentState()
	plan.Name = types.StringValue("Prod")
	// The framework hands Update the private state the plan carried from Read.
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, environmentState()), Config: testConfig(t, s, plan), Private: readResp.Private}
	resp := planResponse(s, req)
	r.Update(ctx, req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + envRoute); !slices.Equal(got, []string{`"e1"`}) {
		t.Errorf("PUT If-Match = %q, want the ETag Read kept", got)
	}
	if got := storedETag(ctx, resp.Private, privateETag); got != `"e2"` {
		t.Errorf("Update kept ETag %q, want the re-read's \"e2\"", got)
	}
}

// State written by an older provider version, or imported and not yet
// refreshed, has no ETag: the PUT goes out unconditionally, with no error.
func TestUpdateWithoutStoredETagSendsNoIfMatch(t *testing.T) {
	for name, withPrivate := range map[string]bool{"empty private state": true, "no private state": false} {
		t.Run(name, func(t *testing.T) {
			api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
				"GET " + envRoute: etagSequence(apiEnvironment(), `"e2"`),
				"PUT " + envRoute: replyStatus(http.StatusNoContent),
			})
			r := &environmentResource{resourceWithClient{client: c}}
			s := resourceSchema(t, r)
			plan := environmentState()
			plan.Name = types.StringValue("Prod")
			req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, environmentState()), Config: testConfig(t, s, plan)}
			resp := resource.UpdateResponse{State: tfsdk.State{Schema: s, Raw: req.Plan.Raw.Copy()}}
			if withPrivate {
				newPrivate(&req.Private)
				resp.Private = req.Private
			}
			r.Update(context.Background(), req, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}
			if got := api.ifMatchOf("PUT " + envRoute); !slices.Equal(got, []string{""}) {
				t.Errorf("PUT If-Match = %q, want none", got)
			}
		})
	}
}

// runEnvironmentConflict updates the environment's name with ETag "e1" kept,
// against a PUT that answers put in turn and a GET that answers get in turn.
func runEnvironmentConflict(t *testing.T, put, get []func(http.ResponseWriter)) (*fakeAPI, resource.UpdateRequest, resource.UpdateResponse) {
	t.Helper()
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"PUT " + envRoute: sequence(put...),
		"GET " + envRoute: sequence(get...),
	})
	r := &environmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	// The state the plan was made from, as Read left it.
	state := environmentState()
	state.ID = types.StringValue("env-id")
	state.RequireChangeReason, state.RequireConfirmation = types.BoolValue(false), types.BoolValue(false)
	plan := state
	plan.Name = types.StringValue("Prod")
	config := plan
	// The config leaves the critical settings out; the plan carries them from
	// state.
	config.RequireChangeReason, config.RequireConfirmation = types.BoolNull(), types.BoolNull()
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, config)}
	seedPrivate(t, &req.Private, privateETag, `"e1"`)
	// The framework starts the response from the plan.
	resp := planResponse(s, req)
	r.Update(context.Background(), req, &resp)
	return api, req, resp
}

func getEnvironment(body map[string]any, etag string) func(http.ResponseWriter) {
	return withETag(etag, replyJSON(http.StatusOK, body))
}

// requirePriorState checks a refused update records the state it started
// from, not the plan.
func requirePriorState(t *testing.T, req resource.UpdateRequest, resp resource.UpdateResponse) {
	t.Helper()
	if !resp.State.Raw.Equal(req.State.Raw) {
		t.Errorf("state after a refused update is not the prior state:\n got %v\nwant %v", resp.State.Raw, req.State.Raw)
	}
}

// The 412 came from a change to nothing Terraform keeps in state (a version
// bump with no visible change): the PUT is retried once with the ETag of the
// re-read, and succeeds.
func TestUpdateRetriesAfterAChangeTerraformDoesNotManage(t *testing.T) {
	api, _, resp := runEnvironmentConflict(t,
		[]func(http.ResponseWriter){replyPreconditionFailed, replyStatus(http.StatusNoContent)},
		[]func(http.ResponseWriter){getEnvironment(apiEnvironment(), `"e2"`), getEnvironment(apiEnvironment(), `"e3"`)})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + envRoute); !slices.Equal(got, []string{`"e1"`, `"e2"`}) {
		t.Errorf("PUT If-Match = %q, want the kept ETag, then the re-read's", got)
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != `"e3"` {
		t.Errorf("kept ETag %q, want the final re-read's", got)
	}
}

// A managed attribute changed: the conflict is reported, naming it, nothing is
// written, and the prior state is kept. Every attribute counts, not only the
// ones this update writes (sort_order isn't changing here).
func TestUpdateReportsAManagedChange(t *testing.T) {
	changed := apiEnvironment()
	changed["name"] = "Production (EU)"
	changed["sortOrder"] = 3
	api, req, resp := runEnvironmentConflict(t, []func(http.ResponseWriter){replyPreconditionFailed},
		[]func(http.ResponseWriter){getEnvironment(changed, `"e2"`)})
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_environment "production"`, "name, sort_order")
	requirePriorState(t, req, resp)
	if got := api.ifMatchOf("PUT " + envRoute); len(got) != 1 {
		t.Errorf("PUT sent %d times, want once", len(got))
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != `"e1"` {
		t.Errorf("kept ETag %q, want \"e1\" unchanged", got)
	}
}

// A setting the config leaves out still counts: the plan carries it from
// state, so a retry would end in an inconsistent result.
func TestUpdateReportsAChangeToAnOmittedSetting(t *testing.T) {
	changed := apiEnvironment()
	changed["requireChangeReason"] = true
	_, req, resp := runEnvironmentConflict(t, []func(http.ResponseWriter){replyPreconditionFailed},
		[]func(http.ResponseWriter){getEnvironment(changed, `"e2"`)})
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_environment "production"`, "require_change_reason")
	requirePriorState(t, req, resp)
}

// The retry is refused too, and the next re-read still shows nothing
// Terraform manages changed: reported as the object changing on the server,
// not as an overwrite averted, and not retried again.
func TestUpdateRetriesOnlyOnce(t *testing.T) {
	api, req, resp := runEnvironmentConflict(t, []func(http.ResponseWriter){replyPreconditionFailed},
		[]func(http.ResponseWriter){getEnvironment(apiEnvironment(), `"e2"`), getEnvironment(apiEnvironment(), `"e3"`)})
	if !resp.Diagnostics.HasError() {
		t.Fatal("want an error")
	}
	e := resp.Diagnostics.Errors()[0]
	if e.Summary() != `featureflip_environment "production" kept changing in Featureflip during the update` ||
		!strings.Contains(e.Detail(), "nothing Terraform manages changed") || strings.Contains(e.Detail(), "overwritten") {
		t.Errorf("diagnostic = %q: %q", e.Summary(), e.Detail())
	}
	requirePriorState(t, req, resp)
	if got := api.ifMatchOf("PUT " + envRoute); !slices.Equal(got, []string{`"e1"`, `"e2"`}) {
		t.Errorf("PUT If-Match = %q, want exactly one retry", got)
	}
}

// The retry is refused because someone changed a managed attribute in
// between: that is the conflict, naming it.
func TestUpdateSecondRefusalNamesAManagedChange(t *testing.T) {
	changed := apiEnvironment()
	changed["sortOrder"] = 3
	_, req, resp := runEnvironmentConflict(t, []func(http.ResponseWriter){replyPreconditionFailed},
		[]func(http.ResponseWriter){getEnvironment(apiEnvironment(), `"e2"`), getEnvironment(changed, `"e3"`)})
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_environment "production"`, "sort_order")
	requirePriorState(t, req, resp)
}

// The first attempt landed, but the gateway answered 503, so the client sent
// it again and got 412 on the write's own new ETag. The re-read holds exactly
// the planned name, so writing it again loses nothing: retried, and applied.
func TestUpdateRetriesWhenItsOwnWriteLanded(t *testing.T) {
	landed := apiEnvironment()
	landed["name"] = "Prod"
	unavailable := replyJSON(http.StatusServiceUnavailable, map[string]any{"error": "unavailable", "message": "busy", "retry_after": 0})
	api, _, resp := runEnvironmentConflict(t,
		[]func(http.ResponseWriter){unavailable, replyPreconditionFailed, replyStatus(http.StatusNoContent)},
		[]func(http.ResponseWriter){getEnvironment(landed, `"e2"`), getEnvironment(landed, `"e3"`)})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + envRoute); !slices.Equal(got, []string{`"e1"`, `"e1"`, `"e2"`}) {
		t.Errorf("PUT If-Match = %q", got)
	}
}

// The PUT went through but reading the environment back failed: the update
// stands, so the apply records the plan and warns rather than failing, and
// the stale ETag is dropped.
func TestUpdateKeepsThePlanWhenTheReadBackFails(t *testing.T) {
	_, req, resp := runEnvironmentConflict(t, []func(http.ResponseWriter){replyStatus(http.StatusNoContent)},
		[]func(http.ResponseWriter){replyJSON(http.StatusInternalServerError, map[string]any{"error": "boom", "message": "boom"})})
	if resp.Diagnostics.HasError() {
		t.Fatalf("a failed read-back must not fail the apply: %v", resp.Diagnostics)
	}
	if resp.Diagnostics.WarningsCount() != 1 {
		t.Errorf("want one warning, got %v", resp.Diagnostics)
	}
	if !resp.State.Raw.Equal(req.Plan.Raw) {
		t.Errorf("state = %v, want the plan", resp.State.Raw)
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != "" {
		t.Errorf("kept ETag %q after a failed read-back, want none", got)
	}
}

// Values only known after the apply are recorded as null, never unknown.
func TestKeepPlanAfterWriteNullsUnknowns(t *testing.T) {
	r := &webhookResource{}
	s := resourceSchema(t, r)
	plan := webhookState()
	plan.Name = types.StringValue("ops-2")
	plan.AutoDisabledAt = types.StringUnknown()
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, webhookState())}
	resp := resource.UpdateResponse{State: tfsdk.State{Schema: s, Raw: req.Plan.Raw.Copy()}}
	keepPlanAfterWrite(context.Background(), req, &resp, "read-back failed", errors.New("boom"))
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	var got webhookModel
	if d := resp.State.Get(context.Background(), &got); d.HasError() {
		t.Fatal(d)
	}
	if !got.AutoDisabledAt.IsNull() || got.Name.ValueString() != "ops-2" {
		t.Errorf("auto_disabled_at = %v, name = %v: want null and the planned name", got.AutoDisabledAt, got.Name)
	}
}

func TestSegmentUpdateSendsIfMatch(t *testing.T) {
	ctx := context.Background()
	const route = "/projects/p/segments/beta"
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"PUT " + route: replyStatus(http.StatusNoContent),
		"GET " + route: etagSequence(map[string]any{"id": "s1", "key": "beta", "name": "Beta 2", "description": nil, "conditions": []any{}}, `"s2"`),
	})
	r := &segmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	state := segmentModel{
		ID: types.StringValue("beta"), Project: types.StringValue("p"), Key: types.StringValue("beta"),
		Name: types.StringValue("Beta"), Description: types.StringNull(),
		Conditions: types.ListNull(types.ObjectType{AttrTypes: conditionAttrTypes()}),
	}
	plan := state
	plan.Name = types.StringValue("Beta 2")
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"s1"`)
	resp := planResponse(s, req)
	r.Update(ctx, req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + route); !slices.Equal(got, []string{`"s1"`}) {
		t.Errorf("PUT If-Match = %q", got)
	}
	if got := storedETag(ctx, resp.Private, privateETag); got != `"s2"` {
		t.Errorf("kept ETag %q", got)
	}
}

func segmentState() segmentModel {
	return segmentModel{
		ID: types.StringValue("s1"), Project: types.StringValue("p"), Key: types.StringValue("beta"),
		Name: types.StringValue("Beta"), Description: types.StringNull(),
		Conditions: types.ListNull(types.ObjectType{AttrTypes: conditionAttrTypes()}),
	}
}

// Conditions the plan can't express as a request fail the update before it
// writes anything: the prior state is kept.
func TestSegmentUpdateKeepsPriorStateWhenConditionsFail(t *testing.T) {
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){})
	r := &segmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	plan := segmentState()
	cond := types.ObjectValueMust(conditionAttrTypes(), map[string]attr.Value{
		"attribute": types.StringValue("plan"), "operator": types.StringValue("Equals"),
		"values": types.ListUnknown(types.StringType), "negate": types.BoolValue(false),
	})
	plan.Conditions = types.ListValueMust(types.ObjectType{AttrTypes: conditionAttrTypes()}, []attr.Value{cond})
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, segmentState()), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"s1"`)
	resp := planResponse(s, req)
	r.Update(context.Background(), req, &resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("want an error")
	}
	requireNoWrites(t, api)
	requirePriorState(t, req, resp)
}

// The segment API reorders conditions and turns a null description into "".
// Neither is a change: the re-check maps the re-read the way Read does.
func TestSegmentConflictRecheckIgnoresServerNormalisation(t *testing.T) {
	const route = "/projects/p/segments/beta"
	cond := func(attr string) map[string]any {
		return map[string]any{"attribute": attr, "operator": "Equals", "values": []string{"x"}, "negate": false}
	}
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"PUT " + route: sequence(replyPreconditionFailed, replyStatus(http.StatusNoContent)),
		"GET " + route: etagSequence(map[string]any{
			"id": "s1", "key": "beta", "name": "Beta", "description": "",
			"conditions": []any{cond("plan"), cond("country")}, // reversed
		}, `"s2"`),
	})
	r := &segmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	conds := conditionsToList(context.Background(), conditionsOf("country", "plan"), &diag.Diagnostics{})
	state := segmentModel{
		ID: types.StringValue("s1"), Project: types.StringValue("p"), Key: types.StringValue("beta"),
		Name: types.StringValue("Beta"), Description: types.StringNull(), Conditions: conds,
	}
	plan := state
	plan.Name = types.StringValue("Beta 2")
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"s1"`)
	resp := planResponse(s, req)
	r.Update(context.Background(), req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + route); !slices.Equal(got, []string{`"s1"`, `"s2"`}) {
		t.Errorf("PUT If-Match = %q, want a retry", got)
	}
}

func webhookState() webhookModel {
	empty := types.SetValueMust(types.StringType, []attr.Value{})
	return webhookModel{
		ID: types.StringValue("w1"), Name: types.StringValue("ops"), URL: types.StringValue("https://example.com/hook"),
		Type: types.StringValue("GenericHttp"), Enabled: types.BoolValue(true), EventTypes: empty, ProjectIDs: empty,
		EnvironmentIDs: empty, Secret: types.StringValue("whsec_x"), SecretID: types.StringValue("sec1"), AutoDisabledAt: types.StringNull(),
	}
}

func apiWebhook(failures int, secrets ...map[string]any) map[string]any {
	return map[string]any{
		"id": "w1", "name": "ops", "url": "https://example.com/hook", "provider": "GenericHttp", "isEnabled": true,
		"eventTypes": []string{}, "projectIds": []string{}, "environmentIds": []string{},
		"consecutiveFailureCount": failures, "autoDisabledAt": nil, "createdAt": "2026-12-01T00:00:00Z",
		"updatedAt": "2026-12-01T00:00:00Z", "secrets": secrets,
	}
}

// A webhook's ETag moves with its delivery failure count and with its signing
// secrets (a featureflip_webhook_secret added or retired, even earlier in the
// same apply). Terraform manages neither, so the PUT is retried.
func TestWebhookUpdateRetriesAfterFailureCountAndSecretChanges(t *testing.T) {
	ctx := context.Background()
	const route = "/webhooks/w1"
	retired := "2026-12-05T00:00:00Z"
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"PUT " + route: sequence(replyPreconditionFailed, replyStatus(http.StatusNoContent)),
		"GET " + route: etagSequence(apiWebhook(3,
			map[string]any{"id": "sec1", "createdAt": "2026-12-01T00:00:00Z", "retiredAt": nil},
			map[string]any{"id": "sec2", "createdAt": "2026-12-02T00:00:00Z", "retiredAt": retired},
		), `"w2"`, `"w3"`),
	})
	r := &webhookResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	plan := webhookState()
	plan.Name = types.StringValue("ops-2")
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, webhookState()), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"w1"`)
	resp := planResponse(s, req)
	r.Update(ctx, req, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + route); !slices.Equal(got, []string{`"w1"`, `"w2"`}) {
		t.Errorf("PUT If-Match = %q", got)
	}
}

func runWebhookUpdate(t *testing.T, routes map[string]func(http.ResponseWriter), state, plan webhookModel) (*fakeAPI, resource.UpdateRequest, resource.UpdateResponse) {
	t.Helper()
	api, c := newFakeAPI(t, routes)
	r := &webhookResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"w1"`)
	resp := planResponse(s, req)
	r.Update(context.Background(), req, &resp)
	return api, req, resp
}

// webhookPlan is a rename of webhookState as Terraform plans it:
// auto_disabled_at, computed with no plan modifier, is unknown.
func webhookPlan() webhookModel {
	m := webhookState()
	m.Name = types.StringValue("ops-2")
	m.AutoDisabledAt = types.StringUnknown()
	return m
}

// The plan leaves auto_disabled_at unknown, so whatever the server set there
// since is no conflict: it would not be overwritten, and any value satisfies
// the plan.
func TestWebhookRecheckAcceptsAnyValueThePlanLeavesUnknown(t *testing.T) {
	const route = "/webhooks/w1"
	disabledOnce := apiWebhook(5, map[string]any{"id": "sec1", "createdAt": "2026-12-01T00:00:00Z", "retiredAt": nil})
	disabledOnce["autoDisabledAt"] = "2026-12-05T00:00:00Z"
	api, _, resp := runWebhookUpdate(t, map[string]func(http.ResponseWriter){
		"PUT " + route: sequence(replyPreconditionFailed, replyStatus(http.StatusNoContent)),
		"GET " + route: etagSequence(disabledOnce, `"w2"`, `"w3"`),
	}, webhookState(), webhookPlan())
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + route); !slices.Equal(got, []string{`"w1"`, `"w2"`}) {
		t.Errorf("PUT If-Match = %q", got)
	}
}

// An imported webhook with several secrets has no secret_id. Once all but one
// are retired (a featureflip_webhook_secret destroyed earlier in this apply),
// Read would adopt the last one; the re-check must not count that as a change,
// and Update never fills it in (the plan holds it as null).
func TestWebhookImportedSecretIDIsNeitherAConflictNorFilledByUpdate(t *testing.T) {
	const route = "/webhooks/w1"
	oneSecret := apiWebhook(0, map[string]any{"id": "sec1", "createdAt": "2026-12-01T00:00:00Z", "retiredAt": nil})
	imported := webhookState()
	imported.Secret, imported.SecretID = types.StringNull(), types.StringNull()
	plan := webhookPlan()
	plan.Secret, plan.SecretID = types.StringNull(), types.StringNull()
	for name, put := range map[string]func(http.ResponseWriter){
		"after a 412": sequence(replyPreconditionFailed, replyStatus(http.StatusNoContent)),
		"without one": replyStatus(http.StatusNoContent),
	} {
		t.Run(name, func(t *testing.T) {
			_, _, resp := runWebhookUpdate(t, map[string]func(http.ResponseWriter){
				"PUT " + route: put,
				"GET " + route: etagSequence(oneSecret, `"w2"`),
			}, imported, plan)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}
			var got webhookModel
			resp.State.Get(context.Background(), &got)
			if !got.SecretID.IsNull() {
				t.Errorf("secret_id = %v: the plan holds null", got.SecretID)
			}
		})
	}
}

// Event types the plan can't express as a request fail the update before it
// writes anything: the prior state is kept.
func TestWebhookUpdateKeepsPriorStateWhenTheRequestFails(t *testing.T) {
	plan := webhookPlan()
	plan.EventTypes = types.SetValueMust(types.StringType, []attr.Value{types.StringUnknown()})
	api, req, resp := runWebhookUpdate(t, map[string]func(http.ResponseWriter){}, webhookState(), plan)
	if !resp.Diagnostics.HasError() {
		t.Fatal("want an error")
	}
	requireNoWrites(t, api)
	requirePriorState(t, req, resp)
}

func TestWebhookUpdateReportsAManagedChange(t *testing.T) {
	const route = "/webhooks/w1"
	disabled := apiWebhook(0)
	disabled["isEnabled"] = false
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"PUT " + route: replyPreconditionFailed,
		"GET " + route: etagSequence(disabled, `"w2"`),
	})
	r := &webhookResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	plan := webhookState()
	plan.Name = types.StringValue("ops-2")
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, webhookState()), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"w1"`)
	resp := planResponse(s, req)
	r.Update(context.Background(), req, &resp)
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_webhook "ops-2"`, "enabled")
	if got := api.ifMatchOf("PUT " + route); len(got) != 1 {
		t.Errorf("PUT sent %d times, want once", len(got))
	}
	requirePriorState(t, req, resp)
}

func runTriggerUpdateWithETag(t *testing.T, plan flagTriggerModel, routes map[string]func(http.ResponseWriter)) (*fakeAPI, resource.UpdateRequest, resource.UpdateResponse) {
	t.Helper()
	f, c := newFakeAPI(t, routes)
	r := &flagTriggerResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, baseTrigger("1")), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"t1"`)
	resp := planResponse(s, req)
	r.Update(context.Background(), req, &resp)
	return f, req, resp
}

// The PUT sends the kept ETag. Its response carries an ETag too, but one
// computed from the server's in-memory result, whose updatedAt is finer than
// the database keeps, so the next GET's differs: the GET's is kept.
func TestFlagTriggerUpdateKeepsAGetETag(t *testing.T) {
	plan := baseTrigger("1")
	plan.Name = types.StringValue("Datadog")
	renamed := apiTrigger(true, "old1")
	renamed["name"] = "Datadog"
	f, _, resp := runTriggerUpdateWithETag(t, plan, map[string]func(http.ResponseWriter){
		"PUT " + triggersPath + "/t1": withETag(`"t-put"`, replyJSON(http.StatusOK, renamed)),
		"GET " + triggersPath + "/t1": withETag(`"t-get"`, replyJSON(http.StatusOK, renamed)),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := f.ifMatchOf("PUT " + triggersPath + "/t1"); !slices.Equal(got, []string{`"t1"`}) {
		t.Errorf("PUT If-Match = %q", got)
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != `"t-get"` {
		t.Errorf("kept ETag %q, want the GET's", got)
	}
}

// When that GET fails, the PUT's response is the state and no ETag is kept.
func TestFlagTriggerUpdateKeepsNoETagWhenTheGetFails(t *testing.T) {
	plan := baseTrigger("1")
	plan.Name = types.StringValue("Datadog")
	renamed := apiTrigger(true, "old1")
	renamed["name"] = "Datadog"
	_, _, resp := runTriggerUpdateWithETag(t, plan, map[string]func(http.ResponseWriter){
		"PUT " + triggersPath + "/t1": withETag(`"t-put"`, replyJSON(http.StatusOK, renamed)),
		"GET " + triggersPath + "/t1": replyServerError,
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != "" {
		t.Errorf("kept ETag %q, want none", got)
	}
}

// A rotation changes the trigger without returning its new ETag, so the kept
// ETag is dropped.
func TestFlagTriggerRotationDropsTheETag(t *testing.T) {
	plan := baseTrigger("2")
	plan.URL, plan.Secret, plan.SecretLastFour = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()
	f, _, resp := runTriggerUpdateWithETag(t, plan, map[string]func(http.ResponseWriter){
		"POST " + triggersPath + "/t1/rotate": replyJSON(http.StatusOK, apiTriggerWithURL("fft_new2")),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := f.ifMatchOf("POST " + triggersPath + "/t1/rotate"); !slices.Equal(got, []string{""}) {
		t.Errorf("rotate If-Match = %q: the endpoint refuses the header", got)
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != "" {
		t.Errorf("kept ETag %q after a rotation, want none", got)
	}
}

// The re-check maps a re-read trigger as Read does: a rename made elsewhere
// is a conflict, and the prior state is kept.
func TestFlagTriggerUpdateReportsAManagedChange(t *testing.T) {
	plan := baseTrigger("1")
	plan.Enabled = types.BoolValue(false)
	renamed := apiTrigger(true, "old1")
	renamed["name"] = "Renamed elsewhere"
	f, req, resp := runTriggerUpdateWithETag(t, plan, map[string]func(http.ResponseWriter){
		"PUT " + triggersPath + "/t1": replyPreconditionFailed,
		"GET " + triggersPath + "/t1": withETag(`"t2"`, replyJSON(http.StatusOK, renamed)),
	})
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_flag_trigger "Grafana"`, "name")
	if got := f.ifMatchOf("PUT " + triggersPath + "/t1"); len(got) != 1 {
		t.Errorf("PUT sent %d times, want once", len(got))
	}
	requirePriorState(t, req, resp)
}

// Creating a disabled trigger takes a PUT after the create; its response ETag
// is not kept either.
func TestFlagTriggerCreateKeepsNoWriteResponseETag(t *testing.T) {
	_, c := newFakeAPI(t, map[string]func(w http.ResponseWriter){
		"POST " + triggersPath:        replyJSON(201, apiTriggerWithURL("fft_abcd")),
		"PUT " + triggersPath + "/t1": withETag(`"t-put"`, replyJSON(200, apiTrigger(false, "abcd"))),
	})
	r := &flagTriggerResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	resp := resource.CreateResponse{State: tfsdkStateNull(s)}
	newPrivate(&resp.Private)
	r.Create(context.Background(), resource.CreateRequest{Plan: testPlan(t, s, createPlan(false)), Config: testConfig(t, s, createPlan(false))}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != "" {
		t.Errorf("kept ETag %q from a write response", got)
	}
}

const flagRoute = "/projects/web/flags/k"

// flagAsRead is baseFlag as Read leaves it against apiFlag: with its variations.
func flagAsRead(t *testing.T) featureFlagModel {
	m := baseFlag()
	m.Variations = variationsList(t,
		variationModel{ID: types.StringValue("v1"), Key: types.StringValue("true"), Name: types.StringValue("True"), Value: types.StringValue("true"), Description: types.StringNull()},
		variationModel{ID: types.StringValue("v2"), Key: types.StringValue("false"), Name: types.StringValue("False"), Value: types.StringValue("false"), Description: types.StringNull()},
	)
	return m
}

func runFlagUpdate(t *testing.T, state, plan featureFlagModel, routes map[string]func(http.ResponseWriter)) (*fakeAPI, resource.UpdateRequest, resource.UpdateResponse) {
	t.Helper()
	f, c := newFakeAPI(t, routes)
	r := &featureFlagResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	config := plan
	config.ID, config.OwnerEmail, config.Permanent, config.ExpiresAt = types.StringNull(), types.StringNull(), types.BoolNull(), types.StringNull()
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, config)}
	seedPrivate(t, &req.Private, privateETag, `"f1"`)
	resp := planResponse(s, req)
	r.Update(context.Background(), req, &resp)
	return f, req, resp
}

// When the PUT is the first write, it carries the ETag itself.
func TestFlagUpdatePutCarriesIfMatch(t *testing.T) {
	plan := baseFlag()
	plan.Name = types.StringValue("Renamed")
	f, _, resp := runFlagUpdate(t, baseFlag(), plan, map[string]func(http.ResponseWriter){
		"PUT " + flagRoute: replyStatus(http.StatusNoContent),
		"GET " + flagRoute: etagSequence(apiFlag("", false, false), `"f2"`),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if !slices.Equal(f.calls, []string{"PUT " + flagRoute, "GET " + flagRoute}) {
		t.Errorf("calls = %v", f.calls)
	}
	if got := f.ifMatchOf("PUT " + flagRoute); !slices.Equal(got, []string{`"f1"`}) {
		t.Errorf("PUT If-Match = %q", got)
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != `"f2"` {
		t.Errorf("kept ETag %q", got)
	}
}

// A restore comes before the PUT and changes the flag, so the ETag is checked
// with a conditional GET before the restore, and the PUT goes out without it:
// it would otherwise fail on the restore's own change.
func TestFlagUpdateChecksETagBeforeARestore(t *testing.T) {
	plan := baseFlag()
	plan.Name = types.StringValue("Renamed")
	f, _, resp := runFlagUpdate(t, archivedFlag(), plan, map[string]func(http.ResponseWriter){
		"GET " + flagRoute:               etagSequence(apiFlag("", false, false), `"f1"`, `"f3"`),
		"POST " + flagRoute + "/restore": replyStatus(http.StatusNoContent),
		"PUT " + flagRoute:               replyStatus(http.StatusNoContent),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	want := []string{"GET " + flagRoute, "POST " + flagRoute + "/restore", "PUT " + flagRoute, "GET " + flagRoute}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	if !slices.Equal(f.ifMatch, []string{`"f1"`, "", "", ""}) {
		t.Errorf("If-Match per call = %q", f.ifMatch)
	}
	if got := storedETag(context.Background(), resp.Private, privateETag); got != `"f3"` {
		t.Errorf("kept ETag %q", got)
	}
}

// The conditional GET fails on a change that leaves every attribute as it
// was: the check runs again with the new ETag, then the archive.
func TestFlagUpdateRetriesAfterAnInvisibleChange(t *testing.T) {
	plan := flagAsRead(t)
	plan.Archived = types.BoolValue(true)
	precondition := 0
	f, _, resp := runFlagUpdate(t, flagAsRead(t), plan, map[string]func(http.ResponseWriter){
		"GET " + flagRoute: func(w http.ResponseWriter) {
			precondition++
			if precondition == 1 {
				replyPreconditionFailed(w)
				return
			}
			etagSequence(apiFlag("", false, false), `"f2"`)(w)
		},
		"POST " + flagRoute + "/archive": replyStatus(http.StatusNoContent),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	want := []string{"GET " + flagRoute, "GET " + flagRoute, "GET " + flagRoute, "POST " + flagRoute + "/archive", "GET " + flagRoute}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	if !slices.Equal(f.ifMatch, []string{`"f1"`, "", `"f2"`, "", ""}) {
		t.Errorf("If-Match per call = %q: check, re-read, check again with the new ETag", f.ifMatch)
	}
}

// The owner is unmanaged when the config omits it, but the plan carries it
// from state, so its change is a conflict too: nothing is written.
func TestFlagUpdateStopsBeforeWritingWhenTheFlagChanged(t *testing.T) {
	plan := flagAsRead(t)
	plan.Archived = types.BoolValue(true)
	renamed := apiFlag("someone@example.com", false, false)
	renamed["name"] = "Renamed in the dashboard"
	precondition := 0
	f, _, resp := runFlagUpdate(t, flagAsRead(t), plan, map[string]func(http.ResponseWriter){
		"GET " + flagRoute: func(w http.ResponseWriter) {
			precondition++
			if precondition == 1 {
				replyPreconditionFailed(w)
				return
			}
			etagSequence(renamed, `"f2"`)(w)
		},
	})
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_feature_flag "k"`, "name, owner_email")
	requireNoWrites(t, f)
}

// The conditional GET before the first write fails outright: nothing was
// written, so the prior state is kept.
func TestFlagUpdateKeepsPriorStateWhenTheCheckFails(t *testing.T) {
	plan := flagAsRead(t)
	plan.Archived = types.BoolValue(true)
	f, req, resp := runFlagUpdate(t, flagAsRead(t), plan, map[string]func(http.ResponseWriter){
		"GET " + flagRoute: replyServerError,
	})
	if !resp.Diagnostics.HasError() {
		t.Fatal("want an error")
	}
	requireNoWrites(t, f)
	requirePriorState(t, req, resp)
}

// Planning the steps fails (variations the plan can't read): nothing is
// written, and the prior state is kept.
func TestFlagUpdateKeepsPriorStateWhenPlanningFails(t *testing.T) {
	plan := flagAsRead(t)
	plan.Name = types.StringValue("Renamed")
	plan.Variations = types.ListValueMust(types.ObjectType{AttrTypes: variationAttrTypes()},
		[]attr.Value{types.ObjectUnknown(variationAttrTypes())})
	f, req, resp := runFlagUpdate(t, flagAsRead(t), plan, map[string]func(http.ResponseWriter){})
	if !resp.Diagnostics.HasError() {
		t.Fatal("want an error")
	}
	requireNoWrites(t, f)
	requirePriorState(t, req, resp)
}

// An earlier apply renamed the flag, then failed to archive it, and this one
// runs with -refresh=false: state still has the old name and the ETag from
// before the rename. The re-read holds the planned name already, so the retry
// runs only what is left: the archive, after a conditional GET with the new
// ETag.
func TestFlagUpdateRerunAfterAPartialApply(t *testing.T) {
	plan := flagAsRead(t)
	plan.Name = types.StringValue("Renamed")
	plan.Archived = types.BoolValue(true)
	renamed := apiFlag("", false, false)
	renamed["name"] = "Renamed"
	f, _, resp := runFlagUpdate(t, flagAsRead(t), plan, map[string]func(http.ResponseWriter){
		"PUT " + flagRoute:               replyPreconditionFailed,
		"GET " + flagRoute:               etagSequence(renamed, `"f2"`, `"f2"`, `"f3"`),
		"POST " + flagRoute + "/archive": replyStatus(http.StatusNoContent),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	want := []string{"PUT " + flagRoute, "GET " + flagRoute, "GET " + flagRoute, "POST " + flagRoute + "/archive", "GET " + flagRoute}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	if !slices.Equal(f.ifMatch, []string{`"f1"`, "", `"f2"`, "", ""}) {
		t.Errorf("If-Match per call = %q", f.ifMatch)
	}
}

// The plan renames the flag and archives it; someone archived it in the
// dashboard first. Archived matches the plan, but the rename must land before
// the archive and Featureflip refuses it now. A conflict naming archived, not
// a retried PUT that fails with the plan recorded.
func TestFlagUpdateRefusesARenameOfAFlagArchivedMeanwhile(t *testing.T) {
	plan := flagAsRead(t)
	plan.Name = types.StringValue("Renamed")
	plan.Archived = types.BoolValue(true)
	f, req, resp := runFlagUpdate(t, flagAsRead(t), plan, map[string]func(http.ResponseWriter){
		"PUT " + flagRoute: sequence(replyPreconditionFailed,
			replyJSON(http.StatusBadRequest, map[string]any{"error": "validation", "message": "Cannot update an archived flag"})),
		"GET " + flagRoute: etagSequence(apiFlag("", false, true), `"f2"`),
	})
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_feature_flag "k"`, "archived")
	if !slices.Equal(f.calls, []string{"PUT " + flagRoute, "GET " + flagRoute}) {
		t.Errorf("calls = %v: nothing may be retried", f.calls)
	}
	requirePriorState(t, req, resp)
}

// The same with an owner change: its endpoint refuses an archived flag too.
func TestFlagUpdateRefusesAnOwnerChangeOnAFlagArchivedMeanwhile(t *testing.T) {
	plan := flagAsRead(t)
	plan.OwnerEmail = types.StringValue("owner@example.com")
	plan.Archived = types.BoolValue(true)
	f, req, resp := runFlagUpdate(t, flagAsRead(t), plan, map[string]func(http.ResponseWriter){
		"GET " + flagRoute: sequence(replyPreconditionFailed, etagSequence(apiFlag("", false, true), `"f2"`)),
		"PUT " + flagRoute + "/owner": replyJSON(http.StatusBadRequest,
			map[string]any{"error": "validation", "message": "Cannot update an archived flag"}),
	})
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_feature_flag "k"`, "archived")
	requireNoWrites(t, f)
	requirePriorState(t, req, resp)
}

// The plan restores and renames the flag; someone restored it in the dashboard
// first. The retry runs the steps from the re-read: the PUT alone, carrying
// the new ETag, rather than a restore with a PUT that checks nothing.
func TestFlagUpdateRetriesWithStepsFromTheReread(t *testing.T) {
	plan := flagAsRead(t)
	plan.Name = types.StringValue("Renamed")
	state := flagAsRead(t)
	state.Archived = types.BoolValue(true)
	f, _, resp := runFlagUpdate(t, state, plan, map[string]func(http.ResponseWriter){
		"GET " + flagRoute:               sequence(replyPreconditionFailed, etagSequence(apiFlag("", false, false), `"f2"`, `"f3"`)),
		"POST " + flagRoute + "/restore": replyStatus(http.StatusNoContent),
		"PUT " + flagRoute:               replyStatus(http.StatusNoContent),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	want := []string{"GET " + flagRoute, "GET " + flagRoute, "PUT " + flagRoute, "GET " + flagRoute}
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %v, want %v", f.calls, want)
	}
	if got := f.ifMatchOf("PUT " + flagRoute); !slices.Equal(got, []string{`"f2"`}) {
		t.Errorf("PUT If-Match = %q", got)
	}
}

// The first write fails outright: nothing was written, so the prior state is
// kept rather than the plan.
func TestFlagUpdateKeepsPriorStateWhenTheFirstWriteFails(t *testing.T) {
	plan := flagAsRead(t)
	plan.Name = types.StringValue("Renamed")
	plan.Archived = types.BoolValue(true)
	f, req, resp := runFlagUpdate(t, flagAsRead(t), plan, map[string]func(http.ResponseWriter){
		"PUT " + flagRoute: replyServerError,
	})
	if !resp.Diagnostics.HasError() {
		t.Fatal("want an error")
	}
	if !slices.Equal(f.calls, []string{"PUT " + flagRoute}) {
		t.Errorf("calls = %v", f.calls)
	}
	requirePriorState(t, req, resp)
}

const flagEnvRoute = "/projects/p/flags/f/environments/production"

func flagEnvPlan(rules ...attr.Value) flagEnvModel {
	m := flagEnvModel{
		ID: types.StringValue("p/f/production"), Project: types.StringValue("p"), Flag: types.StringValue("f"),
		Environment: types.StringValue("production"), Enabled: types.BoolValue(true),
		DefaultVariation: types.StringValue("false"), Strategy: types.StringValue("SingleVariation"),
		Prerequisites: types.ListNull(types.ObjectType{AttrTypes: prereqAttrTypes()}),
		Rules:         types.ListNull(types.ObjectType{AttrTypes: ruleAttrTypes()}),
	}
	if len(rules) > 0 {
		m.Rules = types.ListValueMust(types.ObjectType{AttrTypes: ruleAttrTypes()}, rules)
	}
	return m
}

func flagEnvRule(id, desc string, rollout int64) attr.Value {
	return types.ObjectValueMust(ruleAttrTypes(), map[string]attr.Value{
		"id": types.StringValue(id), "description": types.StringValue(desc), "variation": types.StringValue("true"),
		"rollout_percentage": types.Int64Value(rollout), "segment": types.StringNull(), "bucket_by": types.StringValue("user_id"),
		"condition_groups": types.ListNull(types.ObjectType{AttrTypes: conditionGroupAttrTypes()}),
	})
}

func apiTargeting(desc string, rollout int) map[string]any {
	return map[string]any{"isEnabled": true, "rules": []map[string]any{
		{"id": "r1", "priority": 0, "description": desc, "variationId": "v1", "rolloutPercentage": rollout, "bucketBy": "user_id", "conditionGroups": []any{}},
	}}
}

func flagEnvRoutes(targeting func(http.ResponseWriter)) map[string]func(http.ResponseWriter) {
	return map[string]func(http.ResponseWriter){
		"GET /projects/p/flags/f": replyJSON(http.StatusOK, apiFlag("", false, false)),
		"GET " + flagEnvRoute: etagSequence(map[string]any{
			"isEnabled": true, "defaultVariationId": "v2", "strategy": "SingleVariation",
		}, `"c1"`, `"c2"`),
		"PUT " + flagEnvRoute:                  replyStatus(http.StatusNoContent),
		"GET " + flagEnvRoute + "/targeting":   targeting,
		"PUT " + flagEnvRoute + "/rules/r1":    replyStatus(http.StatusNoContent),
		"DELETE " + flagEnvRoute + "/rules/r1": replyStatus(http.StatusNoContent),
	}
}

func runFlagEnvUpdate(t *testing.T, routes map[string]func(http.ResponseWriter), state, plan flagEnvModel, kv ...string) (*fakeAPI, resource.UpdateRequest, resource.UpdateResponse) {
	t.Helper()
	api, c := newFakeAPI(t, routes)
	r := &flagEnvironmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, kv...)
	// The framework starts the response from the plan.
	resp := planResponse(s, req)
	r.Update(context.Background(), req, &resp)
	return api, req, resp
}

// flag_environment's state comes from two reads, each with its own ETag. The
// configuration ETag goes on the configuration PUT. The rule writes take no
// targeting ETag, so the targeting ETag is checked with a conditional GET
// before the first write (the PUT and toggle change it too). Both are re-read
// after the writes.
func TestFlagEnvironmentUpdateMapsBothETags(t *testing.T) {
	state := flagEnvPlan(flagEnvRule("r1", "old", 10))
	plan := flagEnvPlan(flagEnvRule("r1", "new", 10))
	api, _, resp := runFlagEnvUpdate(t, flagEnvRoutes(etagSequence(apiTargeting("old", 10), `"t1"`, `"t2"`)), state, plan,
		privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("GET " + flagEnvRoute + "/targeting"); !slices.Equal(got, []string{`"t1"`, ""}) {
		t.Errorf("targeting GET If-Match = %q, want the kept ETag, then none on the re-read", got)
	}
	if got := api.ifMatchOf("PUT " + flagEnvRoute); !slices.Equal(got, []string{`"c1"`}) {
		t.Errorf("configuration PUT If-Match = %q", got)
	}
	if got := api.ifMatchOf("PUT " + flagEnvRoute + "/rules/r1"); !slices.Equal(got, []string{""}) {
		t.Errorf("rule PUT If-Match = %q: it would need the rule's own ETag", got)
	}
	check := slices.Index(api.calls, "GET "+flagEnvRoute+"/targeting")
	put := slices.Index(api.calls, "PUT "+flagEnvRoute)
	if check < 0 || put < 0 || check > put {
		t.Errorf("calls = %v: the targeting check must come before the first write", api.calls)
	}
	ctx := context.Background()
	if got := storedETag(ctx, resp.Private, privateETag); got != `"c2"` {
		t.Errorf("kept configuration ETag %q", got)
	}
	if got := storedETag(ctx, resp.Private, privateTargetingETag); got != `"t2"` {
		t.Errorf("kept targeting ETag %q", got)
	}
}

// The targeting check fails, but the re-read targeting maps to the same rules
// (a rule version bumped without a visible change): the whole update runs
// again with the re-read's ETags.
func TestFlagEnvironmentUpdateRetriesWhenRulesAreUnchanged(t *testing.T) {
	state := flagEnvPlan(flagEnvRule("r1", "old", 10))
	plan := flagEnvPlan(flagEnvRule("r1", "new", 10))
	targeting := sequence(replyPreconditionFailed, etagSequence(apiTargeting("old", 10), `"t2"`, `"t2"`, `"t3"`))
	api, _, resp := runFlagEnvUpdate(t, flagEnvRoutes(targeting), state, plan, privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	// Check (412), re-read, check again with the re-read's ETag, final read.
	if got := api.ifMatchOf("GET " + flagEnvRoute + "/targeting"); !slices.Equal(got, []string{`"t1"`, "", `"t2"`, ""}) {
		t.Errorf("targeting GET If-Match = %q", got)
	}
	// The configuration PUT carries the re-read's ETag: the 412 came before it.
	if got := api.ifMatchOf("PUT " + flagEnvRoute); !slices.Equal(got, []string{`"c2"`}) {
		t.Errorf("configuration PUT If-Match = %q", got)
	}
}

// A managed rule attribute changed (here the rollout, as a running ramp moves
// it): the conflict names rules and nothing is written. The API doesn't say
// which rules a ramp owns, so that change can't be told apart from a hand
// edit.
func TestFlagEnvironmentUpdateReportsARuleChange(t *testing.T) {
	state := flagEnvPlan(flagEnvRule("r1", "old", 10))
	plan := flagEnvPlan(flagEnvRule("r1", "new", 10))
	targeting := sequence(replyPreconditionFailed, etagSequence(apiTargeting("old", 50), `"t2"`))
	api, req, resp := runFlagEnvUpdate(t, flagEnvRoutes(targeting), state, plan, privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_flag_environment "p/f/production"`, "rules")
	requireNoWrites(t, api)
	requirePriorState(t, req, resp)
	requireFlagEnvETags(t, resp, `"c1"`, `"t1"`)
}

// A ramp aborted to exactly the configured rollout (or any write already
// holding the planned rules) is no conflict: retried, and applied.
func TestFlagEnvironmentUpdateRetriesWhenTheRulesAlreadyHoldThePlan(t *testing.T) {
	state := flagEnvPlan(flagEnvRule("r1", "beta", 50))
	plan := flagEnvPlan(flagEnvRule("r1", "beta", 10))
	targeting := sequence(replyPreconditionFailed, etagSequence(apiTargeting("beta", 10), `"t2"`, `"t2"`, `"t3"`))
	api, _, resp := runFlagEnvUpdate(t, flagEnvRoutes(targeting), state, plan, privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("GET " + flagEnvRoute + "/targeting"); !slices.Equal(got, []string{`"t1"`, "", `"t2"`, ""}) {
		t.Errorf("targeting GET If-Match = %q", got)
	}
}

// The update adds a rule configured with no description and three
// conditions. Our own write landed, but its reply was a 503 and the client's
// resend got a 412. The re-read shows the new rule as the API keeps it: ""
// for the description, conditions in its own order. It has no entry in state
// yet, so it is normalized against the plan's rule at its position: the rules
// match the plan, and the update retries.
func TestFlagEnvironmentUpdateRetriesWhenItsOwnNewRuleLanded(t *testing.T) {
	state := flagEnvPlan(flagEnvRule("r1", "beta", 10))
	plan := flagEnvPlan(flagEnvRule("r1", "beta", 10), undescribedRule(t, types.StringUnknown()))

	before := apiTargeting("beta", 10)
	landed := withUndescribedRule(apiTargeting("beta", 10))
	unavailable := replyJSON(http.StatusServiceUnavailable, map[string]any{"error": "unavailable", "message": "busy", "retry_after": 0})
	routes := flagEnvRoutes(sequence(etagSequence(before, `"t1"`), etagSequence(landed, `"t2"`)))
	routes["PUT "+flagEnvRoute] = sequence(unavailable, replyPreconditionFailed, replyStatus(http.StatusNoContent))
	routes["PUT "+flagEnvRoute+"/rules/r9"] = replyStatus(http.StatusNoContent)
	routes["PUT "+flagEnvRoute+"/rules/reorder"] = replyStatus(http.StatusNoContent)
	api, _, resp := runFlagEnvUpdate(t, routes, state, plan, privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := api.ifMatchOf("PUT " + flagEnvRoute); !slices.Equal(got, []string{`"c1"`, `"c1"`, `"c2"`}) {
		t.Errorf("configuration PUT If-Match = %q: sent, resent after the 503, retried with the re-read's ETag", got)
	}
}

func TestFlagEnvironmentUpdateReportsAConfigurationChange(t *testing.T) {
	routes := flagEnvRoutes(nil)
	routes["PUT "+flagEnvRoute] = replyPreconditionFailed
	routes["GET "+flagEnvRoute] = etagSequence(map[string]any{
		"isEnabled": false, "defaultVariationId": "v2", "strategy": "SingleVariation",
	}, `"c1"`, `"c2"`)
	plan := flagEnvPlan()
	plan.DefaultVariation = types.StringValue("true")
	_, req, resp := runFlagEnvUpdate(t, routes, flagEnvPlan(), plan, privateETag, `"c1"`)
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_flag_environment "p/f/production"`, "enabled")
	requirePriorState(t, req, resp)
	requireFlagEnvETags(t, resp, `"c1"`, "")
}

// requireFlagEnvETags checks the kept ETags are the ones the update started with.
func requireFlagEnvETags(t *testing.T, resp resource.UpdateResponse, config, targeting string) {
	t.Helper()
	ctx := context.Background()
	if got := storedETag(ctx, resp.Private, privateETag); got != config {
		t.Errorf("kept configuration ETag %q, want %q", got, config)
	}
	if got := storedETag(ctx, resp.Private, privateTargetingETag); got != targeting {
		t.Errorf("kept targeting ETag %q, want %q", got, targeting)
	}
}

func TestFlagEnvironmentUpdateKeepsPriorStateWhenNothingWasWritten(t *testing.T) {
	routes := flagEnvRoutes(replyJSON(http.StatusInternalServerError, map[string]any{"error": "boom", "message": "boom"}))
	state := flagEnvPlan(flagEnvRule("r1", "old", 10))
	plan := flagEnvPlan(flagEnvRule("r1", "new", 10))
	api, _, resp := runFlagEnvUpdate(t, routes, state, plan, privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	if !resp.Diagnostics.HasError() {
		t.Fatal("want the failed targeting check reported")
	}
	for _, call := range api.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Fatalf("wrote %s", call)
		}
	}
	var got flagEnvModel
	resp.State.Get(context.Background(), &got)
	if got.Rules.Equal(plan.Rules) || !got.Rules.Equal(state.Rules) {
		t.Errorf("rules in state = %v, want the prior state's", got.Rules)
	}
}

func TestFlagEnvironmentUpdateKeepsThePlanWhenTheReadBackFails(t *testing.T) {
	routes := flagEnvRoutes(etagSequence(apiTargeting("old", 10), `"t1"`))
	routes["GET "+flagEnvRoute] = sequence(
		withETag(`"c1"`, replyJSON(http.StatusOK, map[string]any{"isEnabled": true, "defaultVariationId": "v2", "strategy": "SingleVariation"})),
		replyJSON(http.StatusInternalServerError, map[string]any{"error": "boom", "message": "boom"}),
	)
	state := flagEnvPlan(flagEnvRule("r1", "old", 10))
	plan := flagEnvPlan(flagEnvRule("r1", "new", 10))
	_, _, resp := runFlagEnvUpdate(t, routes, state, plan, privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	if resp.Diagnostics.HasError() {
		t.Fatalf("a failed read-back must not fail the apply: %v", resp.Diagnostics)
	}
	if resp.Diagnostics.WarningsCount() != 1 {
		t.Errorf("want one warning, got %v", resp.Diagnostics)
	}
	var got flagEnvModel
	resp.State.Get(context.Background(), &got)
	if !got.Rules.Equal(plan.Rules) {
		t.Errorf("rules in state = %v, want the plan's", got.Rules)
	}
	ctx := context.Background()
	if storedETag(ctx, resp.Private, privateETag) != "" || storedETag(ctx, resp.Private, privateTargetingETag) != "" {
		t.Error("ETags kept after a failed read-back")
	}
}

// Read keeps the configuration ETag, and a targeting ETag only while rules are
// managed: one kept from before would be stale by the time rules are managed
// again.
func TestFlagEnvironmentReadKeepsETags(t *testing.T) {
	ctx := context.Background()
	_, c := newFakeAPI(t, flagEnvRoutes(nil))
	r := &flagEnvironmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	state := flagEnvPlan()
	resp := resource.ReadResponse{State: testState(t, s, state)}
	seedPrivate(t, &resp.Private, privateTargetingETag, `"t0"`)
	r.Read(ctx, resource.ReadRequest{State: testState(t, s, state), Private: resp.Private}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	if got := storedETag(ctx, resp.Private, privateETag); got != `"c1"` {
		t.Errorf("configuration ETag %q", got)
	}
	if got := storedETag(ctx, resp.Private, privateTargetingETag); got != "" {
		t.Errorf("targeting ETag %q kept while rules are unmanaged", got)
	}
}

func conditionsOf(attrs ...string) []client.Condition {
	out := make([]client.Condition, 0, len(attrs))
	for _, a := range attrs {
		out = append(out, client.Condition{Attribute: a, Operator: "Equals", Values: []string{"x"}})
	}
	return out
}

// A failed PUT, the only write of these updates, wrote nothing: each keeps
// its prior state rather than recording the plan.
func TestEnvironmentUpdateKeepsPriorStateWhenThePutFails(t *testing.T) {
	_, req, resp := runEnvironmentConflict(t, []func(http.ResponseWriter){replyServerError}, nil)
	if !resp.Diagnostics.HasError() {
		t.Fatal("want an error")
	}
	requirePriorState(t, req, resp)
}

func TestSegmentUpdateKeepsPriorStateWhenThePutFails(t *testing.T) {
	_, c := newFakeAPI(t, map[string]func(http.ResponseWriter){"PUT /projects/p/segments/beta": replyServerError})
	r := &segmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	plan := segmentState()
	plan.Name = types.StringValue("Beta 2")
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, segmentState()), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"s1"`)
	resp := planResponse(s, req)
	r.Update(context.Background(), req, &resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("want an error")
	}
	requirePriorState(t, req, resp)
}

func TestWebhookUpdateKeepsPriorStateWhenThePutFails(t *testing.T) {
	_, req, resp := runWebhookUpdate(t, map[string]func(http.ResponseWriter){"PUT /webhooks/w1": replyServerError}, webhookState(), webhookPlan())
	if !resp.Diagnostics.HasError() {
		t.Fatal("want an error")
	}
	requirePriorState(t, req, resp)
}

func TestFlagTriggerUpdateKeepsPriorStateWhenThePutFails(t *testing.T) {
	plan := baseTrigger("1")
	plan.Name = types.StringValue("Datadog")
	_, req, resp := runTriggerUpdateWithETag(t, plan, map[string]func(http.ResponseWriter){
		"PUT " + triggersPath + "/t1": replyServerError,
	})
	if !resp.Diagnostics.HasError() {
		t.Fatal("want an error")
	}
	requirePriorState(t, req, resp)
}

func TestFlagEnvironmentUpdateKeepsPriorStateWhenTheConfigPutFails(t *testing.T) {
	routes := flagEnvRoutes(nil)
	routes["PUT "+flagEnvRoute] = replyServerError
	plan := flagEnvPlan()
	plan.DefaultVariation = types.StringValue("true")
	api, req, resp := runFlagEnvUpdate(t, routes, flagEnvPlan(), plan, privateETag, `"c1"`)
	if !resp.Diagnostics.HasError() {
		t.Fatal("want an error")
	}
	if got := api.ifMatchOf("PUT " + flagEnvRoute); len(got) != 1 {
		t.Errorf("configuration PUT sent %d times, want once", len(got))
	}
	requirePriorState(t, req, resp)
}

// The trigger changed again between the PUT and the GET that fetches a usable
// ETag. State takes the PUT's response, which is what the plan asked for, and
// the PUT's ETag: it matches no version, so the next write re-reads and finds
// the change.
func TestFlagTriggerUpdateKeepsThePutsResponse(t *testing.T) {
	plan := baseTrigger("1")
	plan.Name = types.StringValue("Datadog")
	renamed := apiTrigger(true, "old1")
	renamed["name"] = "Datadog"
	renamedAgain := apiTrigger(true, "old1")
	renamedAgain["name"] = "Renamed again"
	_, _, resp := runTriggerUpdateWithETag(t, plan, map[string]func(http.ResponseWriter){
		"PUT " + triggersPath + "/t1": withETag(`"t-put"`, replyJSON(http.StatusOK, renamed)),
		"GET " + triggersPath + "/t1": withETag(`"t-get"`, replyJSON(http.StatusOK, renamedAgain)),
	})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	var got flagTriggerModel
	if d := resp.State.Get(context.Background(), &got); d.HasError() {
		t.Fatal(d)
	}
	if got.Name.ValueString() != "Datadog" {
		t.Errorf("name in state = %q, want the PUT's", got.Name.ValueString())
	}
	if etag := storedETag(context.Background(), resp.Private, privateETag); etag != `"t-put"` {
		t.Errorf("kept ETag %q, want the PUT's", etag)
	}
}

// undescribedRule is a rule configured with no description and three
// conditions, a, b and c.
func undescribedRule(t *testing.T, id types.String) attr.Value {
	t.Helper()
	var d diag.Diagnostics
	group := types.ObjectValueMust(conditionGroupAttrTypes(), map[string]attr.Value{
		"operator": types.StringValue("And"), "conditions": conditionsToList(context.Background(), conditionsOf("a", "b", "c"), &d),
	})
	if d.HasError() {
		t.Fatal(d)
	}
	return types.ObjectValueMust(ruleAttrTypes(), map[string]attr.Value{
		"id": id, "description": types.StringNull(), "variation": types.StringValue("true"),
		"rollout_percentage": types.Int64Null(), "segment": types.StringNull(), "bucket_by": types.StringValue("user_id"),
		"condition_groups": types.ListValueMust(types.ObjectType{AttrTypes: conditionGroupAttrTypes()}, []attr.Value{group}),
	})
}

// withUndescribedRule adds undescribedRule as the API returns it: rule r9,
// with "" for its description and its conditions in another order.
func withUndescribedRule(targeting map[string]any) map[string]any {
	targeting["rules"] = append(targeting["rules"].([]map[string]any), map[string]any{
		"id": "r9", "priority": 1, "description": "", "variationId": "v1", "bucketBy": "user_id",
		"conditionGroups": []any{map[string]any{"operator": "And", "conditions": conditionsOf("c", "a", "b")}},
	})
	return targeting
}

// A failed read-back recorded the plan, so the rule that update added is in
// state with no ID. Read normalizes it by position: no drift on the next plan.
func TestFlagEnvironmentReadNormalizesARuleRecordedWithoutAnID(t *testing.T) {
	ctx := context.Background()
	_, c := newFakeAPI(t, flagEnvRoutes(etagSequence(withUndescribedRule(apiTargeting("beta", 10)), `"t1"`)))
	r := &flagEnvironmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	state := flagEnvPlan(flagEnvRule("r1", "beta", 10), undescribedRule(t, types.StringNull()))
	resp := resource.ReadResponse{State: testState(t, s, state)}
	r.Read(ctx, resource.ReadRequest{State: testState(t, s, state)}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	var got flagEnvModel
	resp.Diagnostics.Append(resp.State.Get(ctx, &got)...)
	want := flagEnvPlan(flagEnvRule("r1", "beta", 10), undescribedRule(t, types.StringValue("r9")))
	if !got.Rules.Equal(want.Rules) {
		t.Errorf("rules after Read:\n got %v\nwant %v", got.Rules, want.Rules)
	}
}
