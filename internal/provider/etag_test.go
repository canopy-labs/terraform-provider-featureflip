package provider

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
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

func requireConcurrencyError(t *testing.T, diags diag.Diagnostics, want string) {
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
}

const envRoute = "/projects/p/environments/production"

func apiEnvironment() map[string]any {
	return map[string]any{
		"id": "env-id", "key": "production", "name": "Production", "color": nil, "sortOrder": 0,
		"requireChangeReason": false, "requireConfirmation": false,
	}
}

func environmentState() environmentModel {
	m := baseEnvironment()
	m.ID = types.StringValue("production")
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
	resp := resource.UpdateResponse{State: testState(t, s, environmentState()), Private: readResp.Private}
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
			resp := resource.UpdateResponse{State: testState(t, s, environmentState())}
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

func TestUpdateReportsAChangeSinceThePlan(t *testing.T) {
	ctx := context.Background()
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"PUT " + envRoute: replyPreconditionFailed,
	})
	r := &environmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	plan := environmentState()
	plan.Name = types.StringValue("Prod")
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, environmentState()), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"e1"`)
	resp := resource.UpdateResponse{State: testState(t, s, environmentState()), Private: req.Private}
	r.Update(ctx, req, &resp)
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_environment "production"`)
	if !slices.Equal(api.calls, []string{"PUT " + envRoute}) {
		t.Errorf("calls = %v: a refused write must not be followed by a re-read", api.calls)
	}
	if got := storedETag(ctx, resp.Private, privateETag); got != `"e1"` {
		t.Errorf("kept ETag %q, want \"e1\" unchanged", got)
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
	resp := resource.UpdateResponse{State: testState(t, s, state), Private: req.Private}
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

func TestWebhookUpdateSendsIfMatch(t *testing.T) {
	ctx := context.Background()
	const route = "/webhooks/w1"
	api, c := newFakeAPI(t, map[string]func(http.ResponseWriter){
		"PUT " + route: replyPreconditionFailed,
	})
	r := &webhookResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	empty := types.SetValueMust(types.StringType, []attr.Value{})
	state := webhookModel{
		ID: types.StringValue("w1"), Name: types.StringValue("ops"), URL: types.StringValue("https://example.com/hook"),
		Type: types.StringValue("Generic"), Enabled: types.BoolValue(true), EventTypes: empty, ProjectIDs: empty,
		EnvironmentIDs: empty, Secret: types.StringNull(), SecretID: types.StringNull(), AutoDisabledAt: types.StringNull(),
	}
	plan := state
	plan.Name = types.StringValue("ops-2")
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"w1"`)
	resp := resource.UpdateResponse{State: testState(t, s, state), Private: req.Private}
	r.Update(ctx, req, &resp)
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_webhook "ops-2"`)
	if got := api.ifMatchOf("PUT " + route); !slices.Equal(got, []string{`"w1"`}) {
		t.Errorf("PUT If-Match = %q", got)
	}
}

// The trigger PUT answers with the trigger and its new ETag, which is kept. A
// rotation changes the trigger without one, so the kept ETag is dropped.
func TestFlagTriggerUpdateSendsIfMatch(t *testing.T) {
	ctx := context.Background()
	run := func(t *testing.T, plan flagTriggerModel, routes map[string]func(http.ResponseWriter)) (*fakeAPI, resource.UpdateResponse) {
		f, c := newFakeAPI(t, routes)
		r := &flagTriggerResource{resourceWithClient{client: c}}
		s := resourceSchema(t, r)
		req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, baseTrigger("1")), Config: testConfig(t, s, plan)}
		seedPrivate(t, &req.Private, privateETag, `"t1"`)
		resp := resource.UpdateResponse{State: testState(t, s, baseTrigger("1")), Private: req.Private}
		r.Update(ctx, req, &resp)
		if resp.Diagnostics.HasError() {
			t.Fatal(resp.Diagnostics)
		}
		return f, resp
	}

	t.Run("rename", func(t *testing.T) {
		plan := baseTrigger("1")
		plan.Name = types.StringValue("Datadog")
		renamed := apiTrigger(true, "old1")
		renamed["name"] = "Datadog"
		f, resp := run(t, plan, map[string]func(http.ResponseWriter){
			"PUT " + triggersPath + "/t1": withETag(`"t2"`, replyJSON(http.StatusOK, renamed)),
		})
		if got := f.ifMatchOf("PUT " + triggersPath + "/t1"); !slices.Equal(got, []string{`"t1"`}) {
			t.Errorf("PUT If-Match = %q", got)
		}
		if got := storedETag(ctx, resp.Private, privateETag); got != `"t2"` {
			t.Errorf("kept ETag %q, want the PUT response's", got)
		}
	})
	t.Run("rotate", func(t *testing.T) {
		plan := baseTrigger("2")
		plan.URL, plan.Secret, plan.SecretLastFour = types.StringUnknown(), types.StringUnknown(), types.StringUnknown()
		f, resp := run(t, plan, map[string]func(http.ResponseWriter){
			"POST " + triggersPath + "/t1/rotate": replyJSON(http.StatusOK, apiTriggerWithURL("fft_new2")),
		})
		if got := f.ifMatchOf("POST " + triggersPath + "/t1/rotate"); !slices.Equal(got, []string{""}) {
			t.Errorf("rotate If-Match = %q: the endpoint refuses the header", got)
		}
		if got := storedETag(ctx, resp.Private, privateETag); got != "" {
			t.Errorf("kept ETag %q after a rotation, want none", got)
		}
	})
}

const flagRoute = "/projects/web/flags/k"

func runFlagUpdate(t *testing.T, state, plan featureFlagModel, routes map[string]func(http.ResponseWriter)) (*fakeAPI, resource.UpdateResponse) {
	t.Helper()
	f, c := newFakeAPI(t, routes)
	r := &featureFlagResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, state), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"f1"`)
	resp := resource.UpdateResponse{State: testState(t, s, state), Private: req.Private}
	r.Update(context.Background(), req, &resp)
	return f, resp
}

// When the PUT is the first write, it carries the ETag itself.
func TestFlagUpdatePutCarriesIfMatch(t *testing.T) {
	plan := baseFlag()
	plan.Name = types.StringValue("Renamed")
	f, resp := runFlagUpdate(t, baseFlag(), plan, map[string]func(http.ResponseWriter){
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
	f, resp := runFlagUpdate(t, archivedFlag(), plan, map[string]func(http.ResponseWriter){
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

func TestFlagUpdateStopsBeforeWritingWhenTheFlagChanged(t *testing.T) {
	plan := baseFlag()
	plan.Archived = types.BoolValue(true)
	f, resp := runFlagUpdate(t, baseFlag(), plan, map[string]func(http.ResponseWriter){
		"GET " + flagRoute: replyPreconditionFailed,
	})
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_feature_flag "k"`)
	if !slices.Equal(f.calls, []string{"GET " + flagRoute}) {
		t.Errorf("calls = %v: nothing may be written", f.calls)
	}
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

func flagEnvRule(id, desc string) attr.Value {
	return types.ObjectValueMust(ruleAttrTypes(), map[string]attr.Value{
		"id": types.StringValue(id), "description": types.StringValue(desc), "variation": types.StringValue("true"),
		"rollout_percentage": types.Int64Null(), "segment": types.StringNull(),
		"condition_groups": types.ListNull(types.ObjectType{AttrTypes: conditionGroupAttrTypes()}),
	})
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

// flag_environment's state comes from two reads, each with its own ETag. The
// configuration ETag goes on the configuration PUT. The rule writes take no
// targeting ETag, so the targeting ETag is checked with a conditional GET
// before the first write (the PUT and toggle change it too). Both are re-read
// after the writes.
func TestFlagEnvironmentUpdateMapsBothETags(t *testing.T) {
	ctx := context.Background()
	targeting := map[string]any{"isEnabled": true, "rules": []map[string]any{
		{"id": "r1", "priority": 0, "description": "old", "variationId": "v1", "conditionGroups": []any{}},
	}}
	api, c := newFakeAPI(t, flagEnvRoutes(etagSequence(targeting, `"t1"`, `"t2"`)))
	r := &flagEnvironmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	plan := flagEnvPlan(flagEnvRule("r1", "new"))
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, plan), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	resp := resource.UpdateResponse{State: testState(t, s, plan), Private: req.Private}
	r.Update(ctx, req, &resp)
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
	if got := storedETag(ctx, resp.Private, privateETag); got != `"c2"` {
		t.Errorf("kept configuration ETag %q", got)
	}
	if got := storedETag(ctx, resp.Private, privateTargetingETag); got != `"t2"` {
		t.Errorf("kept targeting ETag %q", got)
	}
}

func TestFlagEnvironmentUpdateStopsWhenTargetingChanged(t *testing.T) {
	api, c := newFakeAPI(t, flagEnvRoutes(replyPreconditionFailed))
	r := &flagEnvironmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	plan := flagEnvPlan(flagEnvRule("r1", "new"))
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, plan), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"c1"`, privateTargetingETag, `"t1"`)
	resp := resource.UpdateResponse{State: testState(t, s, plan), Private: req.Private}
	r.Update(context.Background(), req, &resp)
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_flag_environment "p/f/production"`)
	for _, call := range api.calls {
		if !strings.HasPrefix(call, "GET ") {
			t.Errorf("wrote %s after the targeting check failed", call)
		}
	}
}

func TestFlagEnvironmentUpdateReportsAConfigurationChange(t *testing.T) {
	routes := flagEnvRoutes(nil)
	routes["PUT "+flagEnvRoute] = replyPreconditionFailed
	_, c := newFakeAPI(t, routes)
	r := &flagEnvironmentResource{resourceWithClient{client: c}}
	s := resourceSchema(t, r)
	plan := flagEnvPlan()
	req := resource.UpdateRequest{Plan: testPlan(t, s, plan), State: testState(t, s, plan), Config: testConfig(t, s, plan)}
	seedPrivate(t, &req.Private, privateETag, `"c1"`)
	resp := resource.UpdateResponse{State: testState(t, s, plan), Private: req.Private}
	r.Update(context.Background(), req, &resp)
	requireConcurrencyError(t, resp.Diagnostics, `featureflip_flag_environment "p/f/production"`)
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
