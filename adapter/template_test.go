package adapter

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTemplate(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr string
		check   func(t *testing.T, tmpl *Template)
	}{
		{
			name: "valid POST with all fields",
			yaml: `
adapter: test.search
protocol: http
request:
  method: POST
  path: /v2/search
  headers:
    Content-Type: application/json
  body: '{"q": "test"}'
response:
  extract:
    id: "$.data.id"
`,
			check: func(t *testing.T, tmpl *Template) {
				assert.Equal(t, "test.search", tmpl.Adapter)
				assert.Equal(t, "http", tmpl.Protocol)
				assert.Equal(t, "POST", tmpl.Request.Method)
				assert.Equal(t, "/v2/search", tmpl.Request.Path)
				assert.Equal(t, "application/json", tmpl.Request.Headers["Content-Type"])
				assert.Equal(t, `{"q": "test"}`, tmpl.Request.Body)
				assert.Equal(t, ExtractRule{Path: "$.data.id"}, tmpl.Response.Extract["id"])
			},
		},
		{
			name: "valid GET no body",
			yaml: `
adapter: test.status
protocol: http
request:
  method: GET
  path: /v2/status
response:
  extract:
    healthy: "$.healthy"
`,
			check: func(t *testing.T, tmpl *Template) {
				assert.Equal(t, "GET", tmpl.Request.Method)
				assert.Empty(t, tmpl.Request.Body)
			},
		},
		{
			name: "minimal defaults protocol",
			yaml: `
adapter: test.minimal
request:
  method: GET
  path: /ping
`,
			check: func(t *testing.T, tmpl *Template) {
				assert.Equal(t, "http", tmpl.Protocol)
				assert.Empty(t, tmpl.Response.Extract)
			},
		},
		{
			name:    "missing adapter",
			yaml:    "request:\n  method: GET\n  path: /test\n",
			wantErr: "adapter",
		},
		{
			name:    "missing method",
			yaml:    "adapter: test\nrequest:\n  path: /test\n",
			wantErr: "request.method",
		},
		{
			name:    "missing path",
			yaml:    "adapter: test\nrequest:\n  method: GET\n",
			wantErr: "request.path",
		},
		{
			name:    "invalid YAML",
			yaml:    "adapter: [unterminated\n  :::\n",
			wantErr: "invalid YAML",
		},
		{
			name:    "misspelled extract rule key",
			yaml:    "adapter: test\nrequest:\n  method: GET\n  path: /test\nresponse:\n  extract:\n    id: {path: $.id, optinal: true}\n",
			wantErr: `line 7: unknown key "optinal" in extract rule (did you mean "optional"?)`,
		},
		{
			name:    "removed response validate",
			yaml:    "adapter: test\nrequest:\n  method: GET\n  path: /test\nresponse:\n  validate:\n    schema: s.json\n",
			wantErr: `line 6: unknown key "validate" in template response (valid keys: extract, refusedResource, transform)`,
		},
		{
			name:    "list as an extract rule",
			yaml:    "adapter: test\nrequest:\n  method: GET\n  path: /test\nresponse:\n  extract:\n    id: [$.id]\n",
			wantErr: `line 7: an extract rule must be a path or a mapping, found a list`,
		},
		{
			name:    "unsupported protocol",
			yaml:    "adapter: test\nprotocol: graphql\nrequest:\n  method: GET\n  path: /test\n",
			wantErr: "unsupported protocol",
		},
		{
			name:    "a gRPC template with an HTTP method",
			yaml:    "adapter: test\nprotocol: grpc\nrequest:\n  rpc: shop.v1.Carts/CreateCart\n  method: GET\n",
			wantErr: "request.method belongs to an HTTP template",
		},
		{
			name:    "a gRPC template with a path",
			yaml:    "adapter: test\nprotocol: grpc\nrequest:\n  rpc: shop.v1.Carts/CreateCart\n  path: /carts\n",
			wantErr: "request.path belongs to an HTTP template",
		},
		{
			name:    "a gRPC template with headers",
			yaml:    "adapter: test\nprotocol: grpc\nrequest:\n  rpc: shop.v1.Carts/CreateCart\n  headers:\n    X-Tenant: acme\n",
			wantErr: "a gRPC request sends request.metadata",
		},
		{
			name:    "a gRPC template with a body",
			yaml:    "adapter: test\nprotocol: grpc\nrequest:\n  rpc: shop.v1.Carts/CreateCart\n  body: \"{}\"\n",
			wantErr: "request.body belongs to an HTTP template",
		},
		{
			name:    "a gRPC template without an rpc",
			yaml:    "adapter: test\nprotocol: grpc\nrequest:\n  message: \"{}\"\n",
			wantErr: "template missing required field: request.rpc",
		},
		{
			name:    "a gRPC template whose rpc names no method",
			yaml:    "adapter: test\nprotocol: grpc\nrequest:\n  rpc: Carts\n",
			wantErr: "must name a service and a method",
		},
		{
			name:    "an HTTP template with an rpc",
			yaml:    "adapter: test\nrequest:\n  method: GET\n  path: /test\n  rpc: shop.v1.Carts/CreateCart\n",
			wantErr: "request.rpc belongs to a gRPC template",
		},
		{
			name:    "an HTTP template with metadata",
			yaml:    "adapter: test\nrequest:\n  method: GET\n  path: /test\n  metadata:\n    x-tenant: acme\n",
			wantErr: "an HTTP template sends request.headers",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpl, err := ParseTemplate([]byte(tt.yaml))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.check != nil {
				tt.check(t, tmpl)
			}
		})
	}
}

func TestSubstitutePlaceholders(t *testing.T) {
	tests := []struct {
		name    string
		tmpl    string
		inputs  map[string]any
		want    string
		wantErr string
	}{
		{
			name:   "simple from inputs",
			tmpl:   "hello {{name}}",
			inputs: map[string]any{"name": "world"},
			want:   "hello world",
		},
		{
			name:   "multiple placeholders",
			tmpl:   "{{origin}} to {{destination}}",
			inputs: map[string]any{"origin": "JFK", "destination": "LAX"},
			want:   "JFK to LAX",
		},
		{
			name:    "a placeholder that is not an input is unresolved",
			tmpl:    "Bearer {{auth.token}}",
			inputs:  map[string]any{},
			wantErr: "unresolved placeholders: auth.token",
		},
		{
			name:    "unresolved placeholder",
			tmpl:    "{{missing}}",
			inputs:  map[string]any{},
			wantErr: "missing",
		},
		{
			name:    "multiple unresolved lists all",
			tmpl:    "{{foo}} and {{bar}}",
			inputs:  map[string]any{},
			wantErr: "foo, bar",
		},
		{
			name:   "whitespace in placeholder",
			tmpl:   "{{ name }}",
			inputs: map[string]any{"name": "trimmed"},
			want:   "trimmed",
		},
		{
			name:   "no placeholders passthrough",
			tmpl:   "literal string",
			inputs: map[string]any{},
			want:   "literal string",
		},
		{
			name:   "non-string input int",
			tmpl:   "count={{count}}",
			inputs: map[string]any{"count": 42},
			want:   "count=42",
		},
		{
			name:   "non-string input bool",
			tmpl:   "active={{active}}",
			inputs: map[string]any{"active": true},
			want:   "active=true",
		},
		{
			name:   "all inputs present",
			tmpl:   "{{key}}",
			inputs: map[string]any{"key": "value"},
			want:   "value",
		},
		{
			name:   "array value in regular placeholder",
			tmpl:   `{"ids": {{ids}}}`,
			inputs: map[string]any{"ids": []any{"a", "b"}},
			want:   `{"ids": ["a","b"]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := substitutePlaceholders(tt.tmpl, tt.inputs, renderRaw)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestExpandIterationBlocks(t *testing.T) {
	tests := []struct {
		name    string
		tmpl    string
		inputs  map[string]any
		want    string
		wantErr string
	}{
		{
			name:   "scalar array",
			tmpl:   `[{{#items}}"{{.}}"{{/items}}]`,
			inputs: map[string]any{"items": []any{"a", "b", "c"}},
			want:   `["a","b","c"]`,
		},
		{
			name:   "map array with field access",
			tmpl:   `[{{#items}}{"id":"{{.id}}"}{{/items}}]`,
			inputs: map[string]any{"items": []any{map[string]any{"id": "1"}, map[string]any{"id": "2"}}},
			want:   `[{"id":"1"},{"id":"2"}]`,
		},
		{
			name:   "single element array",
			tmpl:   `[{{#items}}"{{.}}"{{/items}}]`,
			inputs: map[string]any{"items": []any{"only"}},
			want:   `["only"]`,
		},
		{
			name:   "empty array",
			tmpl:   `[{{#items}}"{{.}}"{{/items}}]`,
			inputs: map[string]any{"items": []any{}},
			want:   `[]`,
		},
		{
			name:    "missing variable",
			tmpl:    `{{#missing}}x{{/missing}}`,
			inputs:  map[string]any{},
			wantErr: "not found in inputs",
		},
		{
			name:    "non-array variable",
			tmpl:    `{{#val}}x{{/val}}`,
			inputs:  map[string]any{"val": "string"},
			wantErr: "not an array",
		},
		{
			name:    "unclosed block",
			tmpl:    `{{#items}}body without close`,
			inputs:  map[string]any{"items": []any{"a"}},
			wantErr: "unclosed iteration block",
		},
		{
			name:   "multiple blocks",
			tmpl:   `[{{#a}}"{{.}}"{{/a}}] and [{{#b}}"{{.}}"{{/b}}]`,
			inputs: map[string]any{"a": []any{"x"}, "b": []any{"y", "z"}},
			want:   `["x"] and ["y","z"]`,
		},
		{
			name:   "no blocks passthrough",
			tmpl:   `just a regular template`,
			inputs: map[string]any{},
			want:   `just a regular template`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := substitutePlaceholders(tt.tmpl, tt.inputs, renderRaw)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestExpandConditionalBlocks(t *testing.T) {
	tests := []struct {
		name    string
		tmpl    string
		inputs  map[string]any
		want    string
		wantErr string
	}{
		{
			name:   "present key includes block",
			tmpl:   `before{{?carrier}}, "carrier": "{{carrier}}"{{/carrier}} after`,
			inputs: map[string]any{"carrier": "QF"},
			want:   `before, "carrier": "{{carrier}}" after`,
		},
		{
			name:   "hyphenated key, as from a header parameter",
			tmpl:   `{{?X-Request-Id}}{{X-Request-Id}}{{/X-Request-Id}}`,
			inputs: map[string]any{"X-Request-Id": "req-1"},
			want:   `{{X-Request-Id}}`,
		},
		{
			name:   "bracketed key, as from an array query parameter",
			tmpl:   `/things{{?status[]}}?status[]={{status[]}}{{/status[]}}`,
			inputs: map[string]any{"status[]": []any{"open", "closed"}},
			want:   `/things?status[]={{status[]}}`,
		},
		{
			name:   "absent bracketed key omits block",
			tmpl:   `/things{{?status[]}}?status[]={{status[]}}{{/status[]}}`,
			inputs: map[string]any{},
			want:   `/things`,
		},
		{
			name:   "absent key omits block",
			tmpl:   `before{{?carrier}}, "carrier": "{{carrier}}"{{/carrier}} after`,
			inputs: map[string]any{},
			want:   `before after`,
		},
		{
			name:   "empty string omits block",
			tmpl:   `before{{?carrier}}, "extra": true{{/carrier}} after`,
			inputs: map[string]any{"carrier": ""},
			want:   `before after`,
		},
		{
			name:   "non-string truthy value includes block",
			tmpl:   `{{?count}}count is set{{/count}}`,
			inputs: map[string]any{"count": 42},
			want:   `count is set`,
		},
		{
			name:   "nil value omits block",
			tmpl:   `{{?x}}included{{/x}}`,
			inputs: map[string]any{"x": nil},
			want:   ``,
		},
		{
			name:   "multiple conditional blocks",
			tmpl:   `{{?a}}A{{/a}} {{?b}}B{{/b}}`,
			inputs: map[string]any{"a": "yes"},
			want:   `A `,
		},
		{
			name:   "compound key: first present",
			tmpl:   `before{{?a|b}}INCLUDED{{/a|b}}after`,
			inputs: map[string]any{"a": "yes"},
			want:   `beforeINCLUDEDafter`,
		},
		{
			name:   "compound key: second present",
			tmpl:   `before{{?a|b}}INCLUDED{{/a|b}}after`,
			inputs: map[string]any{"b": "yes"},
			want:   `beforeINCLUDEDafter`,
		},
		{
			name:   "compound key: both present",
			tmpl:   `before{{?a|b}}INCLUDED{{/a|b}}after`,
			inputs: map[string]any{"a": "yes", "b": "also"},
			want:   `beforeINCLUDEDafter`,
		},
		{
			name:   "compound key: neither present",
			tmpl:   `before{{?a|b}}REMOVED{{/a|b}}after`,
			inputs: map[string]any{},
			want:   `beforeafter`,
		},
		{
			name:   "compound key: three keys, middle present",
			tmpl:   `{{?x|y|z}}HIT{{/x|y|z}}`,
			inputs: map[string]any{"y": "present"},
			want:   `HIT`,
		},
		{
			name:    "unclosed conditional block",
			tmpl:    `{{?key}}no close`,
			inputs:  map[string]any{"key": "val"},
			wantErr: "unclosed conditional block",
		},
		{
			name:   "no conditional blocks passthrough",
			tmpl:   `just a regular template`,
			inputs: map[string]any{},
			want:   `just a regular template`,
		},
		{
			name: "realistic SearchModifiers",
			tmpl: `{
  "offersPerPage": 15,
  {{?carrierPreference}}"SearchModifiers": {
    "@type": "SearchModifiers",
    "CarrierPreference": [{"@type": "CarrierPreference", "preferenceType": "Permitted", "carriers": ["{{carrierPreference}}"]}]
  },
  {{/carrierPreference}}"PassengerCriteria": []
}`,
			inputs: map[string]any{"carrierPreference": "QF"},
			want: `{
  "offersPerPage": 15,
  "SearchModifiers": {
    "@type": "SearchModifiers",
    "CarrierPreference": [{"@type": "CarrierPreference", "preferenceType": "Permitted", "carriers": ["{{carrierPreference}}"]}]
  },
  "PassengerCriteria": []
}`,
		},
		{
			name: "realistic SearchModifiers absent",
			tmpl: `{
  "offersPerPage": 15,
  {{?carrierPreference}}"SearchModifiers": {
    "CarrierPreference": [{"carriers": ["{{carrierPreference}}"]}]
  },
  {{/carrierPreference}}"PassengerCriteria": []
}`,
			inputs: map[string]any{},
			want: `{
  "offersPerPage": 15,
  "PassengerCriteria": []
}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := expandConditionalBlocks(tt.tmpl, tt.inputs)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCompoundConditional_SearchModifiers(t *testing.T) {
	body := `{
  "offersPerPage": 15,
  {{?cabinPreference|carrierPreference}}"SearchModifiers": {
    "@type": "SearchModifiers"{{?cabinPreference}},
    "CabinPreference": [
      {
        "@type": "CabinPreference",
        "preferenceType": "Permitted",
        "cabins": {{cabinPreference}}
      }
    ]{{/cabinPreference}}{{?carrierPreference}},
    "CarrierPreference": [
      {
        "@type": "CarrierPreference",
        "preferenceType": "Permitted",
        "carriers": ["{{carrierPreference}}"]
      }
    ]{{/carrierPreference}}
  },
  {{/cabinPreference|carrierPreference}}"PassengerCriteria": []
}`

	tests := []struct {
		name   string
		inputs map[string]any
		check  func(t *testing.T, parsed map[string]any)
	}{
		{
			name:   "neither cabin nor carrier",
			inputs: map[string]any{},
			check: func(t *testing.T, parsed map[string]any) {
				_, hasMods := parsed["SearchModifiers"]
				assert.False(t, hasMods, "SearchModifiers should be absent")
			},
		},
		{
			name:   "cabin only",
			inputs: map[string]any{"cabinPreference": []any{"Business", "First"}},
			check: func(t *testing.T, parsed map[string]any) {
				mods := parsed["SearchModifiers"].(map[string]any)
				assert.NotNil(t, mods["CabinPreference"])
				_, hasCarrier := mods["CarrierPreference"]
				assert.False(t, hasCarrier)
			},
		},
		{
			name:   "carrier only",
			inputs: map[string]any{"carrierPreference": "QF"},
			check: func(t *testing.T, parsed map[string]any) {
				mods := parsed["SearchModifiers"].(map[string]any)
				assert.NotNil(t, mods["CarrierPreference"])
				_, hasCabin := mods["CabinPreference"]
				assert.False(t, hasCabin)
			},
		},
		{
			name:   "both cabin and carrier",
			inputs: map[string]any{"cabinPreference": []any{"Business"}, "carrierPreference": "QF"},
			check: func(t *testing.T, parsed map[string]any) {
				mods := parsed["SearchModifiers"].(map[string]any)
				assert.NotNil(t, mods["CabinPreference"])
				assert.NotNil(t, mods["CarrierPreference"])
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := substitutePlaceholders(body, tt.inputs, renderRaw)
			require.NoError(t, err)

			var parsed map[string]any
			require.NoError(t, json.Unmarshal([]byte(result), &parsed), "output should be valid JSON:\n%s", result)

			assert.NotNil(t, parsed["PassengerCriteria"], "PassengerCriteria should always be present")
			tt.check(t, parsed)
		})
	}
}

func TestFormatValue(t *testing.T) {
	tests := []struct {
		name string
		val  any
		want string
	}{
		{"string", "hello", "hello"},
		{"int", 42, "42"},
		{"bool", true, "true"},
		{"array", []any{"a", "b"}, `["a","b"]`},
		{"nil", nil, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatValue(tt.val)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIterationIntegration_PriceOfferByRef(t *testing.T) {
	body := `{
  "FlightOfferSelection": [
    {
      "FlightOfferIdentifier": {
        "Identifier": {
          "value": "{{offeringId}}"
        }
      },
      "ProductIdentifier": [
        {{#productIds}}
        {"Identifier": {"value": "{{.}}"}}
        {{/productIds}}
      ]
    }
  ]
}`

	inputs := map[string]any{
		"offeringId": "offer-1",
		"productIds": []any{"p0", "p1", "p2"},
	}

	result, err := substitutePlaceholders(body, inputs, renderRaw)
	require.NoError(t, err)

	// Verify valid JSON
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(result), &parsed), "output should be valid JSON: %s", result)

	// Verify 3 ProductIdentifier entries
	selections := parsed["FlightOfferSelection"].([]any)
	require.Len(t, selections, 1)
	sel := selections[0].(map[string]any)
	products := sel["ProductIdentifier"].([]any)
	assert.Len(t, products, 3)

	// Verify each product value
	for i, pid := range []string{"p0", "p1", "p2"} {
		prod := products[i].(map[string]any)
		ident := prod["Identifier"].(map[string]any)
		assert.Equal(t, pid, ident["value"])
	}
}

func TestIterationIntegration_PriceOfferByRef_RoundTrip(t *testing.T) {
	body := `{
  "FlightOfferSelection": [
    {
      "FlightOfferIdentifier": {
        "Identifier": {
          "value": "{{offeringId}}"
        }
      },
      "ProductIdentifier": [
        {{#productIds}}
        {"Identifier": {"value": "{{.}}"}}
        {{/productIds}}
      ]
    }
    {{?returnOfferingId}},{
      "FlightOfferIdentifier": {
        "Identifier": {
          "value": "{{returnOfferingId}}"
        }
      },
      "ProductIdentifier": [
        {{#returnProductIds}}
        {"Identifier": {"value": "{{.}}"}}
        {{/returnProductIds}}
      ]
    }{{/returnOfferingId}}
  ]
}`

	inputs := map[string]any{
		"offeringId":       "offer-out",
		"productIds":       []any{"p0", "p1"},
		"returnOfferingId": "offer-ret",
		"returnProductIds": []any{"r0", "r1", "r2"},
	}

	result, err := substitutePlaceholders(body, inputs, renderRaw)
	require.NoError(t, err)

	// Verify valid JSON
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(result), &parsed), "output should be valid JSON: %s", result)

	// Verify 2 FlightOfferSelection entries (outbound + return)
	selections := parsed["FlightOfferSelection"].([]any)
	require.Len(t, selections, 2)

	// Outbound selection
	outbound := selections[0].(map[string]any)
	outId := outbound["FlightOfferIdentifier"].(map[string]any)["Identifier"].(map[string]any)
	assert.Equal(t, "offer-out", outId["value"])
	outProducts := outbound["ProductIdentifier"].([]any)
	assert.Len(t, outProducts, 2)

	// Return selection
	ret := selections[1].(map[string]any)
	retId := ret["FlightOfferIdentifier"].(map[string]any)["Identifier"].(map[string]any)
	assert.Equal(t, "offer-ret", retId["value"])
	retProducts := ret["ProductIdentifier"].([]any)
	assert.Len(t, retProducts, 3)
	for i, pid := range []string{"r0", "r1", "r2"} {
		prod := retProducts[i].(map[string]any)
		ident := prod["Identifier"].(map[string]any)
		assert.Equal(t, pid, ident["value"])
	}
}

func TestIterationIntegration_PriceOfferByRef_OneWayNoReturn(t *testing.T) {
	// Verify one-way case: no returnOfferingId means conditional block is omitted
	body := `{
  "FlightOfferSelection": [
    {
      "FlightOfferIdentifier": {
        "Identifier": {
          "value": "{{offeringId}}"
        }
      },
      "ProductIdentifier": [
        {{#productIds}}
        {"Identifier": {"value": "{{.}}"}}
        {{/productIds}}
      ]
    }
    {{?returnOfferingId}},{
      "FlightOfferIdentifier": {
        "Identifier": {
          "value": "{{returnOfferingId}}"
        }
      },
      "ProductIdentifier": [
        {{#returnProductIds}}
        {"Identifier": {"value": "{{.}}"}}
        {{/returnProductIds}}
      ]
    }{{/returnOfferingId}}
  ]
}`

	inputs := map[string]any{
		"offeringId": "offer-1",
		"productIds": []any{"p0", "p1", "p2"},
	}

	result, err := substitutePlaceholders(body, inputs, renderRaw)
	require.NoError(t, err)

	// Verify valid JSON
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(result), &parsed), "output should be valid JSON: %s", result)

	// Only 1 selection entry (no return)
	selections := parsed["FlightOfferSelection"].([]any)
	require.Len(t, selections, 1)
}

func TestNormalizeJSONPath(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"$.data.flights", "data.flights"},
		{"data.flights", "data.flights"},
		{"$.items[0].id", "items.0.id"},
		{"$", "@this"},
		{"$.array[0][1].field", "array.0.1.field"},
		{"name", "name"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := normalizeJSONPath(tt.input)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestTemplateAdapter_BuildRequest(t *testing.T) {
	t.Run("POST with body substitution", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Request: TemplateRequest{
				Method: "POST",
				Path:   "/v2/search",
				Headers: map[string]string{
					"Content-Type": "application/json",
				},
				Body: `{"origin": "{{origin}}"}`,
			},
		})

		req, err := a.BuildRequest(
			map[string]any{"origin": "JFK"},
			&EnvironmentConfig{},
		)
		require.NoError(t, err)
		assert.Equal(t, "POST", req.Method)
		assert.Equal(t, "/v2/search", req.Path)
		assert.Equal(t, `{"origin": "JFK"}`, string(req.Body))
	})

	t.Run("GET without body", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Request: TemplateRequest{
				Method: "GET",
				Path:   "/v2/status",
			},
		})

		req, err := a.BuildRequest(map[string]any{}, nil)
		require.NoError(t, err)
		assert.Equal(t, "GET", req.Method)
		assert.Nil(t, req.Body)
	})

	t.Run("header merging config then template", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Request: TemplateRequest{
				Method: "GET",
				Path:   "/test",
				Headers: map[string]string{
					"X-Custom":     "template-value",
					"Content-Type": "application/json",
				},
			},
		})

		config := &EnvironmentConfig{
			Headers: map[string]string{
				"Authorization": "Bearer token",
				"Content-Type":  "text/plain",
			},
		}

		req, err := a.BuildRequest(map[string]any{}, config)
		require.NoError(t, err)
		assert.Equal(t, "Bearer token", req.Headers["Authorization"])
		assert.Equal(t, "application/json", req.Headers["Content-Type"]) // template wins
		assert.Equal(t, "template-value", req.Headers["X-Custom"])
	})

	t.Run("nil config", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Request: TemplateRequest{
				Method:  "GET",
				Path:    "/test",
				Headers: map[string]string{"X-Custom": "value"},
			},
		})

		req, err := a.BuildRequest(map[string]any{}, nil)
		require.NoError(t, err)
		assert.Equal(t, "value", req.Headers["X-Custom"])
	})

	t.Run("path placeholder substitution", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Request: TemplateRequest{
				Method: "POST",
				Path:   "/v2/offers/{{offeringId}}/price",
			},
		})

		req, err := a.BuildRequest(map[string]any{"offeringId": "offer-123"}, nil)
		require.NoError(t, err)
		assert.Equal(t, "/v2/offers/offer-123/price", req.Path)
	})

	t.Run("missing input error", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Request: TemplateRequest{
				Method: "POST",
				Path:   "/v2/search",
				Body:   `{"origin": "{{origin}}"}`,
			},
		})

		_, err := a.BuildRequest(map[string]any{}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "origin")
	})
}

func TestTemplateAdapter_ExtractOutputs(t *testing.T) {
	t.Run("scalar extraction", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Response: TemplateResponse{
				Extract: map[string]ExtractRule{
					"searchId": {Path: "$.data.searchId"},
				},
			},
		})

		resp := &Response{
			StatusCode: 200,
			Body:       []byte(`{"data": {"searchId": "abc-123"}}`),
		}

		outputs, err := a.ExtractOutputs(resp)
		require.NoError(t, err)
		assert.Equal(t, "abc-123", outputs["searchId"])
	})

	t.Run("array extraction", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Response: TemplateResponse{
				Extract: map[string]ExtractRule{
					"flights": {Path: "$.data.flights"},
				},
			},
		})

		resp := &Response{
			StatusCode: 200,
			Body:       []byte(`{"data": {"flights": [{"id": 1}, {"id": 2}]}}`),
		}

		outputs, err := a.ExtractOutputs(resp)
		require.NoError(t, err)
		flights, ok := outputs["flights"].([]any)
		require.True(t, ok, "expected []any, got %T", outputs["flights"])
		assert.Len(t, flights, 2)
	})

	t.Run("multiple outputs", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Response: TemplateResponse{
				Extract: map[string]ExtractRule{
					"id":   {Path: "$.data.id"},
					"name": {Path: "$.data.name"},
				},
			},
		})

		resp := &Response{
			StatusCode: 200,
			Body:       []byte(`{"data": {"id": "x", "name": "test"}}`),
		}

		outputs, err := a.ExtractOutputs(resp)
		require.NoError(t, err)
		assert.Equal(t, "x", outputs["id"])
		assert.Equal(t, "test", outputs["name"])
	})

	t.Run("missing path error", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Response: TemplateResponse{
				Extract: map[string]ExtractRule{
					"missing": {Path: "$.does.not.exist"},
				},
			},
		})

		resp := &Response{
			StatusCode: 200,
			Body:       []byte(`{"data": {}}`),
		}

		_, err := a.ExtractOutputs(resp)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("non-JSON response", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Response: TemplateResponse{
				Extract: map[string]ExtractRule{
					"id": {Path: "$.id"},
				},
			},
		})

		resp := &Response{
			StatusCode: 200,
			Body:       []byte(`not json at all`),
		}

		_, err := a.ExtractOutputs(resp)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not valid JSON")
	})

	t.Run("empty extract map", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Response: TemplateResponse{},
		})

		resp := &Response{
			StatusCode: 200,
			Body:       []byte(`{"data": "irrelevant"}`),
		}

		outputs, err := a.ExtractOutputs(resp)
		require.NoError(t, err)
		assert.Empty(t, outputs)
	})

	t.Run("optional extract path missing is skipped", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Response: TemplateResponse{
				Extract: map[string]ExtractRule{
					"required": {Path: "$.data.id"},
					"optional": {Path: "$.data.missing", Optional: true},
				},
			},
		})

		resp := &Response{
			StatusCode: 200,
			Body:       []byte(`{"data": {"id": "abc-123"}}`),
		}

		outputs, err := a.ExtractOutputs(resp)
		require.NoError(t, err)
		assert.Equal(t, "abc-123", outputs["required"])
		_, hasOptional := outputs["optional"]
		assert.False(t, hasOptional, "optional missing path should not appear in outputs")
	})

	t.Run("optional extract path present is extracted", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Response: TemplateResponse{
				Extract: map[string]ExtractRule{
					"required": {Path: "$.data.id"},
					"optional": {Path: "$.data.name", Optional: true},
				},
			},
		})

		resp := &Response{
			StatusCode: 200,
			Body:       []byte(`{"data": {"id": "abc-123", "name": "test"}}`),
		}

		outputs, err := a.ExtractOutputs(resp)
		require.NoError(t, err)
		assert.Equal(t, "abc-123", outputs["required"])
		assert.Equal(t, "test", outputs["optional"])
	})

	t.Run("bare path without dollar prefix", func(t *testing.T) {
		a := NewTemplateAdapter(Template{
			Response: TemplateResponse{
				Extract: map[string]ExtractRule{
					"id": {Path: "data.id"},
				},
			},
		})

		resp := &Response{
			StatusCode: 200,
			Body:       []byte(`{"data": {"id": "bare-path"}}`),
		}

		outputs, err := a.ExtractOutputs(resp)
		require.NoError(t, err)
		assert.Equal(t, "bare-path", outputs["id"])
	})
}

func TestTemplateAdapter_ValidateInputs(t *testing.T) {
	a := NewTemplateAdapter(Template{})
	assert.Nil(t, a.ValidateInputs(map[string]any{"key": "value"}))
}

func TestTemplateAdapter_ValidateResponse(t *testing.T) {
	a := NewTemplateAdapter(Template{})
	assert.Nil(t, a.ValidateResponse(&Response{StatusCode: 200}))
}

func TestLoadTemplates(t *testing.T) {
	t.Run("valid directory", func(t *testing.T) {
		registry := NewRegistry()
		count, err := LoadTemplates("testdata/templates/valid", registry)
		require.NoError(t, err)
		assert.Equal(t, 3, count)

		names := registry.Names()
		assert.Contains(t, names, "airline.searchFlights")
		assert.Contains(t, names, "airline.getStatus")
		assert.Contains(t, names, "airline.priceOffer")
	})

	t.Run("empty directory", func(t *testing.T) {
		dir := t.TempDir()
		registry := NewRegistry()
		count, err := LoadTemplates(dir, registry)
		require.NoError(t, err)
		assert.Equal(t, 0, count)
	})

	t.Run("invalid template error identifies file", func(t *testing.T) {
		registry := NewRegistry()
		_, err := LoadTemplates("testdata/templates/invalid", registry)
		require.Error(t, err)
		// Should mention the file that failed
		assert.Contains(t, err.Error(), ".yaml")
	})

	t.Run("non-existent directory", func(t *testing.T) {
		registry := NewRegistry()
		_, err := LoadTemplates("testdata/templates/does_not_exist", registry)
		require.Error(t, err)
	})

	t.Run("duplicate adapter names", func(t *testing.T) {
		dir := t.TempDir()

		tmplYAML := []byte("adapter: duplicate.name\nrequest:\n  method: GET\n  path: /test\n")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.yaml"), tmplYAML, 0644))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "b.yaml"), tmplYAML, 0644))

		registry := NewRegistry()
		_, err := LoadTemplates(dir, registry)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already registered")
	})
}

func TestClassifyInputs(t *testing.T) {
	tests := []struct {
		name            string
		tmpl            *Template
		wantRequired    []string
		wantConditional []string
		wantIterable    []string
	}{
		{
			name: "all three categories",
			tmpl: &Template{
				Request: TemplateRequest{
					Method: "POST",
					Path:   "/api/{{version}}/search",
					Body: `{
  "origin": "{{origin}}",
  "destination": "{{destination}}",
  {{?carrierPreference}}"carrier": "{{carrierPreference}}"{{/carrierPreference}},
  "products": [{{#productIds}}"{{.}}"{{/productIds}}]
}`,
				},
			},
			wantRequired:    []string{"destination", "origin", "version"},
			wantConditional: []string{"carrierPreference"},
			wantIterable:    []string{"productIds"},
		},
		{
			name: "a gRPC template's message and metadata",
			tmpl: &Template{
				Protocol: ProtocolGRPC,
				Request: TemplateRequest{
					RPC:      "qdrant.Points/Scroll",
					Metadata: map[string]string{"x-tenant": "{{tenant}}"},
					Message: `{
  "collectionName": "{{collectionName}}",
  "limit": {{limit}}{{?offsetNum}},
  "offset": {"num": "{{offsetNum}}"}{{/offsetNum}},
  "ids": [{{#ids}}{"num": "{{.}}"}{{/ids}}]
}`,
				},
			},
			wantRequired:    []string{"collectionName", "limit", "tenant"},
			wantConditional: []string{"offsetNum"},
			wantIterable:    []string{"ids"},
		},
		{
			name: "bracketed conditional key is not required",
			tmpl: &Template{
				Request: TemplateRequest{
					Method: "GET",
					Path:   `/orders{{?status[]}}?status[]={{status[]}}{{/status[]}}`,
				},
			},
			wantConditional: []string{"status[]"},
		},
		{
			name: "hyphenated conditional header",
			tmpl: &Template{
				Request: TemplateRequest{
					Method:  "GET",
					Path:    "/items",
					Headers: map[string]string{"X-Trace": "{{?X-Trace}}{{X-Trace}}{{/X-Trace}}"},
				},
			},
			wantConditional: []string{"X-Trace"},
		},
		{
			name: "no body template",
			tmpl: &Template{
				Request: TemplateRequest{
					Method: "GET",
					Path:   "/api/{{resource}}/{{id}}",
				},
			},
			wantRequired:    []string{"id", "resource"},
			wantConditional: nil,
			wantIterable:    nil,
		},
		{
			name: "conditional with inner keys",
			tmpl: &Template{
				Request: TemplateRequest{
					Method: "POST",
					Path:   "/search",
					Body: `{
  "origin": "{{origin}}",
  {{?returnDate}}"returnDate": "{{returnDate}}", "returnOrigin": "{{returnOrigin}}"{{/returnDate}}
}`,
				},
			},
			wantRequired:    []string{"origin"},
			wantConditional: []string{"returnDate", "returnOrigin"},
			wantIterable:    nil,
		},
		{
			name: "header placeholders",
			tmpl: &Template{
				Request: TemplateRequest{
					Method:  "GET",
					Path:    "/test",
					Headers: map[string]string{"Authorization": "Bearer {{token}}"},
				},
			},
			wantRequired:    []string{"token"},
			wantConditional: nil,
			wantIterable:    nil,
		},
		{
			name: "iteration only",
			tmpl: &Template{
				Request: TemplateRequest{
					Method: "POST",
					Path:   "/batch",
					Body:   `[{{#items}}{"id":"{{.id}}"}{{/items}}]`,
				},
			},
			wantRequired:    nil,
			wantConditional: nil,
			wantIterable:    []string{"items"},
		},
		{
			name: "compound conditional key",
			tmpl: &Template{
				Request: TemplateRequest{
					Method: "POST",
					Path:   "/search",
					Body: `{
  "required": "{{origin}}",
  {{?cabinPref|carrierPref}}"mods": {
    {{?cabinPref}}"cabin": "{{cabinPref}}"{{/cabinPref}}
    {{?carrierPref}}"carrier": "{{carrierPref}}"{{/carrierPref}}
  },
  {{/cabinPref|carrierPref}}"end": true
}`,
				},
			},
			wantRequired:    []string{"origin"},
			wantConditional: []string{"cabinPref", "carrierPref"},
			wantIterable:    nil,
		},
		{
			name: "empty template",
			tmpl: &Template{
				Request: TemplateRequest{
					Method: "GET",
					Path:   "/health",
				},
			},
			wantRequired:    nil,
			wantConditional: nil,
			wantIterable:    nil,
		},
		{
			name: "complex roundtrip template",
			tmpl: &Template{
				Request: TemplateRequest{
					Method: "POST",
					Path:   "/api/price",
					Body: `{
  "offeringId": "{{offeringId}}",
  "products": [{{#productIds}}"{{.}}"{{/productIds}}]
  {{?returnOfferingId}},
  "returnOffering": "{{returnOfferingId}}",
  "returnProducts": [{{#returnProductIds}}"{{.}}"{{/returnProductIds}}]
  {{/returnOfferingId}}
}`,
				},
			},
			wantRequired:    []string{"offeringId"},
			wantConditional: []string{"returnOfferingId", "returnProductIds"},
			wantIterable:    []string{"productIds", "returnProductIds"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, cond, iter := ClassifyInputs(tt.tmpl)
			assert.Equal(t, tt.wantRequired, req, "required")
			assert.Equal(t, tt.wantConditional, cond, "conditional")
			assert.Equal(t, tt.wantIterable, iter, "iterable")
		})
	}
}

func TestParseTemplateFile(t *testing.T) {
	t.Run("valid file", func(t *testing.T) {
		tmpl, err := ParseTemplateFile("testdata/templates/valid/search_flights.yaml")
		require.NoError(t, err)
		assert.Equal(t, "airline.searchFlights", tmpl.Adapter)
	})

	t.Run("non-existent file", func(t *testing.T) {
		_, err := ParseTemplateFile("testdata/templates/nonexistent.yaml")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reading template file")
	})
}

func TestTemplate_SuppliedFields(t *testing.T) {
	tmpl := &Template{
		Request: TemplateRequest{
			Method: "POST",
			Path:   "/pet?dryRun=true&owner={{owner}}{{?page}}&page={{page}}{{/page}}",
			Headers: map[string]string{
				"Content-Type": "application/json",
				"X-Trace":      "{{?X-Trace}}{{X-Trace}}{{/X-Trace}}",
				"X-Tenant":     "{{tenant}}",
			},
			Body: `{
  "name": "{{name}}",
  "status": "{{status}}",
  "photoUrls": [],
  "category": {"id": {{categoryId}}, "name": "dogs"},
  "note": "a \\"quoted\\": value"{{?tags}},
  "tags": {{tags}}{{/tags}},
  "items": [{{#items}}{"sku": "{{.sku}}"}{{/items}}]
}`,
		},
	}

	got := tmpl.SuppliedFields()

	want := map[string]bool{
		"dryRun": true, "owner": true,
		"Content-Type": true, "X-Tenant": true,
		"name": true, "status": true, "photoUrls": true, "category": true, "note": true, "items": true,
	}
	assert.Equal(t, want, got, "conditional fields (page, X-Trace, tags) and nested keys (id, sku) are not supplied unconditionally")
}

func TestParseTemplate_GRPC(t *testing.T) {
	tmpl, err := ParseTemplate([]byte(`adapter: createCart
protocol: grpc

request:
  rpc: shop.v1.Carts/CreateCart
  metadata:
    x-tenant: "{{tenant}}"
  message: |
    {"customerId": "{{customerId}}"}

response:
  extract:
    cartId: cartId
    subtotal: $.subtotal
`))
	require.NoError(t, err)
	assert.Equal(t, ProtocolGRPC, tmpl.Protocol)
	assert.Equal(t, "shop.v1.Carts/CreateCart", tmpl.Request.RPC)
	assert.Equal(t, "shop.v1.Carts", tmpl.Request.Service())
	assert.Equal(t, "CreateCart", tmpl.Request.MethodName())
	assert.Equal(t, "{{tenant}}", tmpl.Request.Metadata["x-tenant"])
	assert.Contains(t, tmpl.Request.Message, "{{customerId}}")

	// Extraction is unchanged: a gRPC response is read as JSON like any other.
	assert.Equal(t, "cartId", tmpl.Response.Extract["cartId"].GJSONPath())
	assert.Equal(t, "subtotal", tmpl.Response.Extract["subtotal"].GJSONPath())
}

func TestTemplateAdapter_BuildGRPCRequest(t *testing.T) {
	tmpl, err := ParseTemplate([]byte(`adapter: createCart
protocol: grpc
request:
  rpc: shop.v1.Carts/CreateCart
  metadata:
    x-tenant: "{{tenant}}"
  message: |
    {"customerId": "{{customerId}}"}
`))
	require.NoError(t, err)

	req, err := NewTemplateAdapter(*tmpl).BuildRequest(
		map[string]any{"tenant": "acme", "customerId": "c-1"},
		&EnvironmentConfig{
			Headers:   map[string]string{"Accept": "application/json", "X-Trace": "on"},
			Protected: map[string]string{"Authorization": "Bearer tok"},
		})
	require.NoError(t, err)

	assert.Equal(t, ProtocolGRPC, req.Protocol)
	assert.True(t, req.IsGRPC())
	assert.Equal(t, "shop.v1.Carts/CreateCart", req.Path)
	assert.Empty(t, req.Method, "a gRPC request has no verb")
	assert.JSONEq(t, `{"customerId":"c-1"}`, string(req.Body))

	// The credential reaches a gRPC call as metadata, and a template cannot
	// replace it.
	assert.Equal(t, "Bearer tok", req.Headers["Authorization"])
	assert.Equal(t, "acme", req.Headers["x-tenant"])
	assert.Equal(t, "on", req.Headers["X-Trace"], "environment headers still travel")
	assert.NotContains(t, req.Headers, "Accept", "Accept has no meaning when descriptors decide the encoding")
}

func TestTemplateAdapter_GRPCMessageEscapesValues(t *testing.T) {
	// The message is JSON, so a value carrying a quote must not break it.
	tmpl, err := ParseTemplate([]byte("adapter: t\nprotocol: grpc\nrequest:\n  rpc: s.S/M\n  message: '{\"note\": \"{{note}}\"}'\n"))
	require.NoError(t, err)

	req, err := NewTemplateAdapter(*tmpl).BuildRequest(map[string]any{"note": `he said "hi"`}, &EnvironmentConfig{})
	require.NoError(t, err)
	assert.JSONEq(t, `{"note":"he said \"hi\""}`, string(req.Body))
}

func TestTemplateAdapter_GRPCProtectedMetadataWinsOverTheTemplate(t *testing.T) {
	tmpl, err := ParseTemplate([]byte("adapter: t\nprotocol: grpc\nrequest:\n  rpc: s.S/M\n  metadata:\n    authorization: Bearer template\n  message: \"{}\"\n"))
	require.NoError(t, err)

	req, err := NewTemplateAdapter(*tmpl).BuildRequest(nil, &EnvironmentConfig{
		Protected: map[string]string{"Authorization": "Bearer real"},
	})
	require.NoError(t, err)
	assert.Equal(t, "Bearer real", req.Headers["Authorization"])
	assert.NotContains(t, req.Headers, "authorization", "the protected entry replaces the template's, whatever its case")
}
