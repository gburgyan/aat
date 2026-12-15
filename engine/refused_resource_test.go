package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gburgyan/aat/adapter"
	"github.com/gburgyan/aat/graph"
	"github.com/gburgyan/aat/plan"
)

// intentsAPI creates payment intents the way Stripe does: a card of
// "declined" is refused with a 402 whose error still holds the intent it
// created, "missing" is refused with a 400 that created nothing, "broken" is
// refused with an intent that has no id, and any other card makes pi_ok.
// Every intent is pi_1 when refused. It records the intents it cancels.
type intentsAPI struct {
	mu      sync.Mutex
	cancels []string
}

func (a *intentsAPI) handler(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/payment_intents/"), "/cancel")
		a.cancels = append(a.cancels, id)
		_, _ = w.Write([]byte(`{"id": "` + id + `", "status": "canceled"}`))
	case r.Method == http.MethodGet:
		id := strings.TrimPrefix(r.URL.Path, "/payment_intents/")
		_, _ = w.Write([]byte(`{"id": "` + id + `", "status": "requires_payment_method"}`))
	default:
		var body struct {
			Card string `json:"card"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch body.Card {
		case "declined":
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error": {"code": "card_declined", "message": "Your card was declined.",
				"payment_intent": {"id": "pi_1", "status": "requires_payment_method"}}}`))
		case "missing":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error": {"code": "parameter_missing", "message": "Missing required param: amount."}}`))
		case "broken":
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error": {"code": "card_declined", "payment_intent": {"status": "requires_payment_method"}}}`))
		default:
			_, _ = w.Write([]byte(`{"id": "pi_ok", "status": "succeeded"}`))
		}
	}
}

// buildIntentsEngine builds an engine for intentsAPI. createIntent's template
// names error.payment_intent as its refusedResource when refused is set.
func buildIntentsEngine(t *testing.T, refused bool) (*Engine, *intentsAPI) {
	t.Helper()
	api := &intentsAPI{}
	server := httptest.NewServer(http.HandlerFunc(api.handler))
	t.Cleanup(server.Close)

	g := &graph.Graph{Version: "1.0.0", Nodes: map[string]*graph.Node{
		"createIntent": {Name: "createIntent", Adapter: "t.createIntent",
			Inputs: []graph.Input{{Name: "card", Type: "string"}},
			Outputs: []graph.Output{
				{Name: "paymentIntentId", Type: "string", Display: "PaymentIntent"},
				{Name: "status", Type: "string"},
			},
			Cleanup: graph.CleanupPairing{Node: "cancelIntent"}},
		"cancelIntent": {Name: "cancelIntent", Adapter: "t.cancelIntent",
			Inputs: []graph.Input{{Name: "paymentIntentId", Type: "string"}}, Outputs: []graph.Output{{Name: "status", Type: "string"}}},
		"getIntent": {Name: "getIntent", Adapter: "t.getIntent",
			Inputs:  []graph.Input{{Name: "paymentIntentId", Type: "string", Default: &graph.InputDefault{From: "createIntent.paymentIntentId"}}},
			Outputs: []graph.Output{{Name: "status", Type: "string"}}},
	}}
	createResponse := adapter.TemplateResponse{Extract: map[string]adapter.ExtractRule{
		"paymentIntentId": {Path: "id"},
		"status":          {Path: "status"},
	}}
	if refused {
		createResponse.RefusedResource = "error.payment_intent"
	}
	statusOnly := adapter.TemplateResponse{Extract: map[string]adapter.ExtractRule{"status": {Path: "status"}}}
	registry := adapter.NewRegistry()
	for name, tmpl := range map[string]adapter.Template{
		"t.createIntent": {Request: adapter.TemplateRequest{Method: "POST", Path: "/payment_intents",
			Headers: map[string]string{"Content-Type": "application/json"}, Body: `{"card": "{{card}}"}`},
			Response: createResponse},
		"t.cancelIntent": {Request: adapter.TemplateRequest{Method: "POST", Path: "/payment_intents/{{paymentIntentId}}/cancel"}, Response: statusOnly},
		"t.getIntent":    {Request: adapter.TemplateRequest{Method: "GET", Path: "/payment_intents/{{paymentIntentId}}"}, Response: statusOnly},
	} {
		tmpl.Adapter, tmpl.Protocol = name, "http"
		require.NoError(t, registry.Register(name, adapter.NewTemplateAdapter(tmpl)))
	}
	return NewEngine(g, registry, NewExecutorRouter(adapter.NewHTTPExecutor(server.URL), &adapter.EnvironmentConfig{})), api
}

func intentsPlan(steps ...plan.Step) *plan.Plan {
	return &plan.Plan{Metadata: plan.Metadata{GraphVersion: "1.0.0"}, Execution: plan.Execution{Steps: steps}}
}

func payWith(card string) plan.Step {
	return plan.Step{ID: "pay", Node: "createIntent", Values: map[string]plan.StepValue{"card": {Default: card}}}
}

// TestRun_RefusedResource_UnexpectedRefusalCleansUp checks that a refusal the
// plan didn't expect still fails the run, and that the intent the refusal
// created is read from the error body and cancelled by its id.
func TestRun_RefusedResource_UnexpectedRefusalCleansUp(t *testing.T) {
	eng, api := buildIntentsEngine(t, true)
	result := eng.Run(context.Background(), intentsPlan(payWith("declined")))

	assert.Equal(t, OutcomeFailed, result.Outcome)
	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), `step "pay" (createIntent) returned status 402`)
	require.Len(t, result.Steps, 1)
	step := result.Steps[0]
	assert.NoError(t, step.Error)
	assert.Equal(t, "error.payment_intent", step.RefusedResource)
	assert.Equal(t, map[string]any{"paymentIntentId": "pi_1", "status": "requires_payment_method"}, step.Outputs)
	assert.Equal(t, []DisplayOutput{{Label: "PaymentIntent", Name: "paymentIntentId", Value: "pi_1"}}, step.DisplayOutputs)
	assert.Equal(t, "error.payment_intent", convertStepResult(step, "").RefusedResource, "the archive says where the outputs came from")

	require.Len(t, result.CleanupResults, 1)
	assert.Equal(t, "cancelIntent", result.CleanupResults[0].Node)
	assert.Equal(t, []string{"pi_1"}, api.cancels)
}

// TestRun_RefusedResource_ExpectedRefusal checks that a refusal the plan
// expects still has its assertions read the error body, while a later step
// reads the intent it created, and cleanup cancels it.
func TestRun_RefusedResource_ExpectedRefusal(t *testing.T) {
	eng, api := buildIntentsEngine(t, true)
	decline := payWith("declined")
	decline.ExpectFailure = &plan.ExpectFailure{Status: plan.HTTPStatuses([]int{402})}
	decline.Assertions = &plan.Assertions{Mechanical: []plan.MechanicalAssertion{
		{Type: "fieldEquals", Path: "error.code", Value: "card_declined"},
		{Type: "predicate", Expr: `error.payment_intent.status == "requires_payment_method"`},
	}}
	read := plan.Step{ID: "read", Node: "getIntent", DependsOn: []string{"pay"}, Values: map[string]plan.StepValue{
		"paymentIntentId": {From: "pay.paymentIntentId"},
	}}

	result := eng.Run(context.Background(), intentsPlan(decline, read))

	require.Equal(t, OutcomePassed, result.Outcome, "error: %v", result.Error)
	require.Len(t, result.Steps, 2)
	assert.True(t, result.Steps[0].Validation.Passed, "assertions read the error body: %+v", result.Steps[0].Validation)
	assert.Equal(t, "pi_1", result.Steps[1].Inputs["paymentIntentId"], "a later step reads what the refusal created")
	assert.Equal(t, []string{"pi_1"}, api.cancels)
}

// TestRun_RefusedResource_NothingCreated checks that a refusal whose error
// body holds no resource stores no outputs and pushes no cleanup, and that
// without the template's refusedResource a refusal is read as before.
func TestRun_RefusedResource_NothingCreated(t *testing.T) {
	eng, api := buildIntentsEngine(t, true)
	missing := payWith("missing")
	missing.ExpectFailure = &plan.ExpectFailure{Status: plan.HTTPStatuses([]int{400})}
	result := eng.Run(context.Background(), intentsPlan(missing))
	require.Equal(t, OutcomePassed, result.Outcome, "error: %v", result.Error)
	assert.Nil(t, result.Steps[0].Outputs)
	assert.Empty(t, result.Steps[0].RefusedResource)
	assert.Empty(t, result.CleanupResults)
	assert.Empty(t, api.cancels)

	eng, api = buildIntentsEngine(t, false)
	result = eng.Run(context.Background(), intentsPlan(payWith("declined")))
	assert.Equal(t, OutcomeFailed, result.Outcome)
	assert.Nil(t, result.Steps[0].Outputs)
	assert.Empty(t, result.CleanupResults, "a template that names no refusedResource creates nothing on a refusal")
	assert.Empty(t, api.cancels)
}

// TestRun_RefusedResource_Unreadable checks that a refusal whose resource is
// there but can't be read is an error that says so, as a success whose
// outputs can't be read is.
func TestRun_RefusedResource_Unreadable(t *testing.T) {
	eng, api := buildIntentsEngine(t, true)
	result := eng.Run(context.Background(), intentsPlan(payWith("broken")))

	assert.Equal(t, OutcomeError, result.Outcome)
	require.Error(t, result.Error)
	assert.Contains(t, result.Error.Error(), `reading the resource the refused request created, at error.payment_intent: extract path "paymentIntentId" (id) not found`)
	assert.Empty(t, api.cancels)
}
