package adapter

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// declineBody is a 402 a payments API answers a declined confirmation with,
// holding the intent the request created all the same.
const declineBody = `{"error": {"code": "card_declined", "message": "Your card was declined.",
	"payment_intent": {"id": "pi_1", "status": "requires_payment_method", "amount": 1500}}}`

func createIntentTemplate(t *testing.T, response string) *TemplateAdapter {
	t.Helper()
	tmpl, err := ParseTemplate([]byte("adapter: createIntent\nrequest: {method: POST, path: /payment_intents}\n" + response))
	require.NoError(t, err)
	return NewTemplateAdapter(*tmpl)
}

func TestRefusedOutputs(t *testing.T) {
	a := createIntentTemplate(t, `
response:
  refusedResource: error.payment_intent
  extract:
    paymentIntentId: id
    status: status
    requestId: {header: Request-Id, optional: true}
`)
	resp := &Response{StatusCode: 402, Headers: http.Header{"Request-Id": {"req_9"}}, Body: []byte(declineBody)}

	outputs, created, err := a.RefusedOutputs(resp)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, map[string]any{"paymentIntentId": "pi_1", "status": "requires_payment_method", "requestId": "req_9"}, outputs,
		"body rules read the resource; header rules read the refused response")
	assert.Equal(t, declineBody, string(resp.Body), "the response is left as it was")

	for name, body := range map[string]string{
		"no resource":          `{"error": {"code": "parameter_missing"}}`,
		"null resource":        `{"error": {"code": "card_declined", "payment_intent": null}}`,
		"resource as an id":    `{"error": {"code": "card_declined", "payment_intent": "pi_1"}}`,
		"body that isn't JSON": `<html>Payment Required</html>`,
	} {
		t.Run(name, func(t *testing.T) {
			outputs, created, err := a.RefusedOutputs(&Response{StatusCode: 402, Body: []byte(body)})
			assert.NoError(t, err)
			assert.False(t, created)
			assert.Nil(t, outputs)
		})
	}

	_, created, err = a.RefusedOutputs(&Response{StatusCode: 402, Body: []byte(`{"error": {"payment_intent": {"status": "requires_payment_method"}}}`)})
	assert.True(t, created, "the resource is there")
	assert.EqualError(t, err, `extract path "paymentIntentId" (id) not found in response; mark the rule optional: true or give it a default`)

	plain := createIntentTemplate(t, "response:\n  extract:\n    paymentIntentId: id\n")
	_, created, err = plain.RefusedOutputs(&Response{StatusCode: 402, Body: []byte(declineBody)})
	assert.NoError(t, err)
	assert.False(t, created, "a template without refusedResource reads nothing from a refusal")
}

func TestRefusedOutputs_Transform(t *testing.T) {
	a := createIntentTemplate(t, `
response:
  refusedResource: $.error.payment_intent
  transform: |
    outputs.paymentIntentId = json_path("id")
    outputs.open = json_path("status") ~= "canceled"
    return outputs
`)
	outputs, created, err := a.RefusedOutputs(&Response{StatusCode: 402, Body: []byte(declineBody)})
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, map[string]any{"paymentIntentId": "pi_1", "open": true}, outputs, "the transform reads the resource as its body")
}

func TestParseTemplate_RefusedResource(t *testing.T) {
	tests := []struct {
		name     string
		response string
		wantErr  string
	}{
		{"with extract rules", "response:\n  refusedResource: error.payment_intent\n  extract: {paymentIntentId: id}\n", ""},
		{"with a transform", "response:\n  refusedResource: error.payment_intent\n  transform: return outputs\n", ""},
		{"nothing to read it by", "response:\n  refusedResource: error.payment_intent\n",
			"response.refusedResource needs response.extract or response.transform to read the resource's outputs by"},
		{"the whole body", "response:\n  refusedResource: $\n  extract: {paymentIntentId: id}\n",
			`response.refusedResource "$" must name the field of the error body that holds the resource, as in error.payment_intent`},
		{"blank", "response:\n  refusedResource: \" \"\n  extract: {paymentIntentId: id}\n",
			`response.refusedResource " " must name the field of the error body that holds the resource, as in error.payment_intent`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseTemplate([]byte("adapter: createIntent\nrequest: {method: POST, path: /payment_intents}\n" + tt.response))
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}
