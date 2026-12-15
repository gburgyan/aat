package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gburgyan/aat/adapter"
	"github.com/gburgyan/aat/graph"
	"github.com/gburgyan/aat/plan"
)

func TestErrorBodyMessage(t *testing.T) {
	long := strings.Repeat("x", maxErrorMessageLen+20)
	tests := []struct {
		name string
		body string
		want string
	}{
		{"error object", `{"error": {"code": "card_declined", "message": "Your card was declined."}}`, "Your card was declined. [code: card_declined]"},
		{"error object without code", `{"error": {"message": "Not allowed"}}`, "Not allowed"},
		{"list of errors", `{"errors": [{"title": "Feature unavailable", "message": "This feature is unavailable.", "code": "unavailable_feature"}], "meta": {"status": 403}}`, "This feature is unavailable. [code: unavailable_feature]"},
		{"JSON:API detail", `{"errors": [{"status": "422", "title": "Invalid", "detail": "name is required", "code": "required"}]}`, "name is required [code: required]"},
		{"JSON:API title only", `{"errors": [{"title": "Invalid attribute"}]}`, "Invalid attribute"},
		{"OAuth 2.0", `{"error": "invalid_grant", "error_description": "The code has expired"}`, "The code has expired [code: invalid_grant]"},
		{"top-level message and numeric code", `{"message": "Rate limited", "code": 1015}`, "Rate limited [code: 1015]"},
		{"problem+json", `{"type": "https://example.com/probs/out-of-credit", "title": "Out of credit", "detail": "Your balance is 30, but that costs 50."}`, "Your balance is 30, but that costs 50."},
		{"problem+json title only", `{"type": "about:blank", "title": "Forbidden", "status": 403}`, "Forbidden"},
		{"plain error string", `{"error": "not found"}`, "not found"},
		{"whitespace collapsed", `{"message": "line one\n   line two\t"}`, "line one line two"},
		{"long message cut", `{"message": "` + long + `"}`, strings.Repeat("x", maxErrorMessageLen) + "…"},
		{"error object without a message falls through", `{"error": {"code": "E1"}, "message": "Outer"}`, "Outer"},
		{"non-string message skipped", `{"message": {"text": "nested"}}`, ""},
		{"empty message skipped", `{"message": "  "}`, ""},
		{"no known field", `{"status": "failed", "reason": "secret-ish"}`, ""},
		{"not JSON", `<html><body>Bad Gateway</body></html>`, ""},
		{"empty", ``, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, errorBodyMessage([]byte(tt.body)))
		})
	}
}

func TestFailureStatusText(t *testing.T) {
	assert.Equal(t, "status 404", failureStatusText(nil, 404), "no response")
	assert.Equal(t, "status 502", failureStatusText(&adapter.Response{StatusCode: 502, Body: []byte("Bad Gateway")}, 502), "a body that isn't JSON")
	assert.Equal(t, "status 404: cart not found [code: NOT_FOUND]",
		failureStatusText(&adapter.Response{StatusCode: 404, Body: []byte(`{"error": {"code": "NOT_FOUND", "message": "cart not found"}}`)}, 404))
	grpc := &adapter.Response{StatusCode: 404, Protocol: "grpc", GRPC: &adapter.GRPCStatus{Code: 5, Name: "NOT_FOUND", Message: "no such payment"},
		Body: []byte(`{"message": "from the envelope"}`)}
	assert.Equal(t, "gRPC NOT_FOUND: no such payment", failureStatusText(grpc, 404), "a gRPC status says it in its own message")
}

// featureUnavailable is a 403 error body in a list of errors, such as an API
// gives for a feature an account no longer has.
const featureUnavailable = `{"errors": [{"title": "Feature unavailable", "type": "unavailable_feature_error", "message": "This feature is unavailable.", "code": "unavailable_feature"}], "meta": {"status": 403}}`

// runAgainst403 runs one createSession step, whose outputs on success are
// urlIssued and urlHost, against a server that refuses every request with
// featureUnavailable.
func runAgainst403(t *testing.T, step plan.Step) *RunResult {
	t.Helper()
	g := &graph.Graph{Version: "1.0.0", Nodes: map[string]*graph.Node{
		"createSession": {Name: "createSession", Adapter: "test.createSession", Outputs: []graph.Output{
			{Name: "urlIssued", Type: "boolean"}, {Name: "urlHost", Type: "string"},
		}},
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(featureUnavailable))
	}))
	t.Cleanup(server.Close)
	registry := adapter.NewRegistry()
	require.NoError(t, registry.Register("test.createSession", &stubAdapter{method: "POST", path: "/sessions",
		response: map[string]any{"urlIssued": true, "urlHost": "links.example.com"}}))
	eng := NewEngine(g, registry, NewExecutorRouter(adapter.NewHTTPExecutor(server.URL), &adapter.EnvironmentConfig{}))
	step.Node = "createSession"
	return eng.Run(context.Background(), &plan.Plan{
		Metadata:  plan.Metadata{GraphVersion: "1.0.0"},
		Execution: plan.Execution{Steps: []plan.Step{step}},
	})
}

// TestEngine_Run_FailureSaysWhatTheAPISaid checks that a step refused with an
// error body ends the run with what the body says, and that a predicate over
// the outputs it would have had says why they are missing.
func TestEngine_Run_FailureSaysWhatTheAPISaid(t *testing.T) {
	result := runAgainst403(t, plan.Step{ID: "session", Assertions: &plan.Assertions{Mechanical: []plan.MechanicalAssertion{
		{Type: "predicate", Expr: `urlIssued == true && urlHost == "links.example.com"`},
	}}})

	assert.Equal(t, OutcomeFailed, result.Outcome)
	assert.EqualError(t, result.Error, `step "session" (createSession) returned status 403: This feature is unavailable. [code: unavailable_feature]`)
	require.Len(t, result.Steps, 1)
	v := result.Steps[0].Validation
	require.NotNil(t, v)
	require.Len(t, v.Results, 1)
	assert.False(t, v.Results[0].Passed)
	assert.Contains(t, v.Results[0].Message, `unknown field "urlIssued": the step returned 403, so the predicate read the error body, not outputs`)
}

// TestEngine_Run_FailurePredicateOverErrorBody checks that a predicate that
// reads the error body on purpose is evaluated as before.
func TestEngine_Run_FailurePredicateOverErrorBody(t *testing.T) {
	result := runAgainst403(t, plan.Step{
		ExpectFailure: &plan.ExpectFailure{Status: plan.HTTPStatuses([]int{403})},
		Assertions: &plan.Assertions{Mechanical: []plan.MechanicalAssertion{
			{Type: "predicate", Expr: `meta.status == 403`},
		}},
	})

	assert.Equal(t, OutcomePassed, result.Outcome, "error: %v", result.Error)
}

// TestEngine_Run_WrongFailureSaysWhatTheAPISaid checks that an expectFailure
// step refused with another status says what the response said.
func TestEngine_Run_WrongFailureSaysWhatTheAPISaid(t *testing.T) {
	result := runAgainst403(t, plan.Step{ExpectFailure: &plan.ExpectFailure{Status: plan.HTTPStatuses([]int{422})}})

	assert.Equal(t, OutcomeFailed, result.Outcome)
	assert.EqualError(t, result.Error, `step "createSession": expected failure status 422 but got 403: This feature is unavailable. [code: unavailable_feature]`)
}
