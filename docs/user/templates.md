# Templates

A graph says what an operation takes and returns; a template says how that becomes an HTTP request and where in the response the outputs live. One small file per operation is what lets a reviewer, or an AI tool, read exactly the call in question and nothing else.

Templates define how AAT translates graph node inputs into requests and extracts outputs from responses. Each template is a YAML file that maps to one graph node via its `adapter` name.

This page describes HTTP templates. A template can also declare `protocol: grpc`, which replaces `method`/`path` with an `rpc`, `headers` with `metadata`, and `body` with a `message`; everything else on this page — placeholders, conditional and iteration blocks, extraction, Lua transforms — is the same. See [gRPC](grpc.md).

## Overview

Every node in the graph that makes an API call needs a corresponding template. The template specifies the HTTP method, path, headers, and body (with placeholders for dynamic values) on the request side, and extraction rules for pulling outputs from the JSON response. Templates are the bridge between the abstract graph model and concrete HTTP calls.

## File Structure

Templates live in a directory passed via `--templates` (or resolved from the [project manifest](project-setup.md)). AAT loads all `.yaml` and `.yml` files from this directory and registers each one by its `adapter` field. Subdirectories are ignored.

The file name does not matter — only the `adapter` field links a template to a graph node. By convention, the file is named after the adapter (e.g., `listProducts.yaml` for `adapter: listProducts`), but this is not enforced.

```
templates/
  listProducts.yaml      # adapter: listProducts
  createOrder.yaml       # adapter: createOrder
  cancelOrder.yaml       # adapter: cancelOrder
```

Each template's `adapter` field must be unique across all loaded templates — duplicate adapter names cause a load error.

## Request Definition

### Method and Path

```yaml
adapter: getProduct
protocol: http

request:
  method: GET
  path: /products/{{productId}}
```

The `method` field accepts any HTTP method: GET, POST, PUT, DELETE, PATCH, etc. The `path` is appended to the environment's `apiBaseUrl` at execution time.

The `protocol` field is `http` when omitted. Set it to `grpc` for a gRPC call, which names an `rpc` instead — see [gRPC](grpc.md). A template that mixes the two protocols' fields is rejected by name rather than quietly ignored.

### Headers

```yaml
request:
  method: POST
  path: /orders
  headers:
    Content-Type: application/json
    Accept: application/json
    X-Custom-Header: "{{customValue}}"
```

Headers support `{{placeholder}}` substitution. Static headers like `Content-Type` are set directly; dynamic headers use placeholders resolved from step inputs. A header whose whole value is one placeholder (`{{requestId}}`) is not sent when that input has no value: absent, null, or `""`. Neither is a header whose whole value is a conditional block that resolves to nothing. A placeholder inside other text, such as `Bearer {{token}}`, still fails the request when it has no value. A template header replaces an environment or plan header of the same name, but not the auth credential or a header an overlay sets — see [Header Merge Order](#header-merge-order). To send a generated idempotency key, see [Idempotency Key Header](#idempotency-key-header).

### Body

```yaml
request:
  method: POST
  path: /orders
  headers:
    Content-Type: application/json
  body: |
    {
      "productId": "{{productId}}",
      "quantity": {{quantity}},
      "currency": "{{currency}}"
    }
```

The body is a string template with `{{placeholder}}` substitution. In a JSON body, put quotes around a placeholder for a string value, and none around a number, a boolean, or an array or object. AAT escapes each value for where it lands; see [Escaping](#escaping).

A form-encoded body is written as `form:`, a mapping of field names to values, in place of `body:`:

```yaml
request:
  method: POST
  path: /returns
  form:
    order_id: "{{orderId}}"
    reason: "{{reason}}"
    skus[]: "{{skus}}"
    note: "Return for {{orderId}}"
    source:
      channel: web
```

- **Content-Type.** The request is sent as `application/x-www-form-urlencoded`, replacing an environment or plan `Content-Type`. A template header can add a charset. A template `Content-Type` of another type is an error, and so is a credential or overlay header that changes it.
- **Encoding.** Every key and value is URL-encoded, and the brackets of a key are kept.
- **A value that is one placeholder** sends that input's value, and the field is left out when the input has no value: absent, null, `""`, or an empty list or map. With no `reason`, the request above sends no `reason` pair, so an optional field needs no conditional block.
- **Lists.** A list value repeats the key as written. With `tags` set to `[a, b]`, `tags[]: "{{tags}}"` sends `tags[]=a&tags[]=b`, and `tags: "{{tags}}"` sends `tags=a&tags=b`. A literal list does the same: `fields[]: [status, total]`.
- **Maps.** A nested mapping writes bracketed keys, so the `source` above sends `source[channel]=web`. An input whose value is a map does the same, in key order, and a map or list inside a list writes indexed keys: `items[0][sku]=s1`.
- **Other text** is rendered and sent as one value: `note=Return+for+ord_0017`. A placeholder in it still needs a value, and a value that holds only conditional blocks is left out when they render to nothing.
- **Not allowed:** placeholders in field names, iteration blocks, and YAML aliases or merge keys. Duplicate fields, and fields that nesting would send twice, are errors when the template loads.

Validation matches an input to the field it fills, so `order_id: "{{orderId}}"` counts `orderId` as the spec's `order_id` field (see [OAS Alignment](validation.md#oas-alignment)).

A form body can also be a `body:` string sent with `Content-Type: application/x-www-form-urlencoded`, written as the query string it sends. Whitespace around it, such as the final newline a `body: |` block keeps, is removed, so write the pairs on one line. Bracketed keys such as `metadata[source]={{source}}` are sent as written, and an iteration block can write one pair per element (see [Iteration Blocks](#iteration-blocks)):

```yaml
request:
  method: POST
  path: /refunds
  headers:
    Content-Type: application/x-www-form-urlencoded
  body: 'orderId={{orderId}}&amount={{amount}}{{#skus}}&skus[]={{.}}{{/skus}}'
```

## Placeholders

Templates use `{{key}}` placeholders that are resolved at execution time. Whitespace inside braces is tolerated: `{{ key }}` works the same as `{{key}}`.

### Escaping

Each value is escaped for the place it fills, so a value cannot change the shape of the request:

| Where the placeholder is | What happens to the value |
|--------------------------|---------------------------|
| Path, before the first `?` | URL-encoded as one path segment: `a/b c` becomes `a%2Fb%20c`. A list's elements are encoded one by one and joined with commas: `/items/{{ids}}` becomes `/items/1,2` |
| Path, after the first `?` | URL-encoded as a query component: `a&b` becomes `a%26b`. A list right after `key=` repeats the pair, so `tags={{tags}}` becomes `tags=a&tags=b`, and an empty list sends `tags=`. Anywhere else in the query, a list's elements are joined with commas |
| JSON body, inside quotes | JSON-escaped, so a quote, backslash, or newline stays inside the string |
| JSON body, outside quotes | Written as JSON: numbers in plain digits, arrays and objects as JSON, a null value as `null`. A string goes in as it is |
| `form:` value | URL-encoded, and so is its key, apart from brackets. A value that is one placeholder with no value leaves its field out; see [Body](#body) |
| Form body string (`application/x-www-form-urlencoded`) | URL-encoded. A list right after `key=` repeats the pair, as in a query. Whitespace around the body is removed |
| Header, or any other body | Inserted as text |

A body counts as JSON when its `Content-Type` contains `json`, or when it has no `Content-Type` and starts with `{` or `[`. Values that iteration blocks insert are escaped the same way. To send a malformed payload on purpose, give the step a `rawBody`, which replaces the rendered body.

### Resolution

A placeholder is filled from the **step inputs** — the values resolved for the node's inputs from the plan, graph defaults, layers, and upstream steps. The key is the input name.

A template reads only the step inputs. To use a value from env.yaml `values:`, declare an input for it and give the input a default with an `{{env.KEY}}` expression:

```yaml
# graph.yaml — the node's input
- name: postalCode
  type: string
  default: "{{env.postalCode}}"   # OS environment first, then env.yaml values
```

The template then uses `{{postalCode}}`. See [Value Resolution: Environment Variables](value-flow.md#environment-variables).

If a placeholder can't be resolved, AAT reports an error:

```
path substitution: unresolved placeholders: productId
```

### Placeholders in Different Fields

Placeholders work in `path`, `headers`, and `body`:

```yaml
request:
  method: POST
  path: /orders/{{orderId}}/items       # path parameter
  headers:
    X-Session-Id: "{{sessionId}}"       # header value
    X-Request-Id: "{{requestId}}"
  body: |                               # body fields
    {
      "productId": "{{productId}}",
      "quantity": {{quantity}}
    }
```

## Conditional Blocks

Conditional blocks include or exclude sections of a template based on whether an input is present and non-empty.

**Syntax:** `{{?key}}...{{/key}}`

When `key` is present in the step inputs and has a non-empty value (non-empty string, non-nil value), the block content is included. Otherwise, the entire block — including the tags — is removed. Block keys may contain letters, digits, underscores, and hyphens, and may end in `[]`, so an input named after a header parameter works — `{{?X-Request-Id}}...{{/X-Request-Id}}` — and so does one named after an array query parameter: `{{?status[]}}?status[]={{status[]}}{{/status[]}}`.

```yaml
body: |
  {
    "orderId": "{{orderId}}"
    {{?giftWrap}},
    "giftWrap": true,
    "giftMessage": "{{giftMessage}}"
    {{/giftWrap}}
    {{?shippingPriority}},
    "shipping": {
      "priority": "{{shippingPriority}}"
      {{?deliveryDate}},"requestedDate": "{{deliveryDate}}"{{/deliveryDate}}
    }
    {{/shippingPriority}}
  }
```

In this example, the `shipping` block is only included when the plan supplies a `shippingPriority` value. Conditional blocks can be nested — the inner `{{?deliveryDate}}` block only appears if both `shippingPriority` and `deliveryDate` are provided.

Conditional blocks are useful for optional API features like additional metadata, optional sub-resources, or feature flags:

```yaml
body: |
  {
    "customer": {
      "name": "{{customerName}}",
      "email": "{{email}}"
      {{?billingAddress}},
      "billingAddress": {
        "street": "{{billingStreet}}",
        "city": "{{billingCity}}",
        "postalCode": "{{billingPostalCode}}"
      }
      {{/billingAddress}}
      {{?promoCode}},
      "promotion": {
        "code": "{{promoCode}}"
      }
      {{/promoCode}}
    }
  }
```

Conditional blocks are expanded before placeholder substitution, so a block guarded by `{{?key}}` will have its `{{key}}` placeholder replaced only if the block is included.

### Compound Conditionals

When a JSON object contains multiple optional sub-sections, use the compound conditional syntax `{{?a|b|c}}...{{/a|b|c}}`. The block is included when **any** of the listed keys is present. Individual sub-sections inside the block use their own simple conditionals.

```yaml
body: |
  {
    {{?cabinPreference|carrierPreference}}"SearchModifiers": {
      "@type": "SearchModifiers"{{?cabinPreference}},
      "CabinPreference": [
        {
          "preferenceType": "Permitted",
          "cabins": {{cabinPreference}}
        }
      ]{{/cabinPreference}}{{?carrierPreference}},
      "CarrierPreference": [
        {
          "preferenceType": "Permitted",
          "carriers": ["{{carrierPreference}}"]
        }
      ]{{/carrierPreference}}
    },
    {{/cabinPreference|carrierPreference}}"PassengerCriteria": []
  }
```

This produces valid JSON for all four combinations: neither key, cabin only, carrier only, or both. Without compound conditionals, handling N optional sub-sections would require 2^N nested blocks. Compound conditionals scale linearly — add one more `|key` to the wrapper and one more inner `{{?...}}` block.

## Iteration Blocks

Iteration blocks repeat a section of a template for each element in an array input.

**Syntax:** `{{#key}}...{{/key}}`

The block body is repeated for each element in the array. What joins the copies depends on where the block is:

- **In a form body, or in a path after its first `?`:** a block whose body writes a whole `key=value` pair joins the copies with `&`, so `{{#tags}}tags[]={{.}}{{/tags}}` sends `tags[]=a&tags[]=b`. A block whose body starts or ends with `&`, such as `{{#tags}}&tags[]={{.}}{{/tags}}`, is repeated with nothing between the copies, so an empty list sends nothing.
- **Everywhere else,** including a JSON body and a block in the middle of a pair, the copies are separated by commas.

Inside the block:

- **`{{.}}`** — the element value itself (for scalar arrays)
- **`{{.fieldName}}`** — a named field from a map element (letters, digits, and underscores only)
- **`{{@index}}`** — the element's position, counting from 0, for keys such as `items[{{@index}}][sku]`

Blocks don't nest: a block inside another is not repeated for each element of the outer one.

The input must exist and be an array; otherwise the request fails. Wrap the block in a conditional when the input is optional, as in the second example below. A plan sets a list as `itemIds: [item-1, item-2]`, or as a list of maps for `{{.fieldName}}` (see [Literal Values](value-flow.md#literal-values)).

```yaml
body: |
  {
    "lineItems": [
      {{#itemIds}}
      {"itemId": "{{.}}"}
      {{/itemIds}}
    ]
  }
```

If `itemIds` is `["item-1", "item-2", "item-3"]`, this produces:

```json
{
  "lineItems": [
    {"itemId": "item-1"},
    {"itemId": "item-2"},
    {"itemId": "item-3"}
  ]
}
```

Iteration blocks can be combined with conditional blocks — a conditional wrapping an iteration, or vice versa. They can name the same list, as below: each closing tag closes the innermost open block with its name.

```yaml
body: |
  {
    "order": {
      "primaryItem": "{{primaryItemId}}"
      {{?additionalItemIds}},
      "additionalItems": [
        {{#additionalItemIds}}
        {"itemId": "{{.}}"}
        {{/additionalItemIds}}
      ]
      {{/additionalItemIds}}
    }
  }
```

## Input Classification

Based on how inputs are used in the template, AAT classifies them as:

- **Required** — appears in a regular `{{key}}` placeholder; must be resolved or the request fails
- **Conditional** — appears only inside `{{?key}}...{{/key}}` blocks, or as the whole value of a header or `form:` field; the block, header, or field is left out if the input is absent
- **Iterable** — appears as the array in a `{{#key}}...{{/key}}` block; must be an array value

This classification is used by validation to distinguish genuinely missing inputs from intentionally optional ones. A header or `form:` field whose whole value names something that isn't an input of the node is an error, since it would never be sent.

## Response Extraction

The `response.extract` section defines how to pull values from a JSON response body. Each entry maps an output name (matching the graph node's output) to an extraction rule.

### Scalar Extraction

For scalar outputs, use a bare string path:

```yaml
response:
  extract:
    orderId: "id"
    orderStatus: "status"
    customerEmail: "customer.email"
    firstItemName: "items.0.name"
```

### Array Extraction

For array outputs where downstream steps need to select individual elements by field name, use the object form with `path` and `fields`:

```yaml
response:
  extract:
    products:
      path: "data.products"
      fields:
        productId: "id"
        name: "name"
        price: "pricing.retail"
```

The `path` specifies where to find the array in the response. The `fields` map transforms each array element into a flat object with named keys. Each entry maps a logical field name (matching the graph's `elementFields`) to a gjson path within the element.

Before transformation, a raw element might look like:

```json
{"id": "p-42", "name": "Widget", "pricing": {"retail": 19.99, "wholesale": 12.50}, "sku": "W-042"}
```

After transformation, the engine sees:

```json
{"productId": "p-42", "name": "Widget", "price": 19.99}
```

This is especially valuable when the raw JSON uses deeply nested paths:

```yaml
response:
  extract:
    results:
      path: "response.data.searchResults"
      fields:
        resultId: "id"
        score: "metadata.relevance.score"
        itemRef: "associations.0.items.0.ref"
```

The template flattens deeply nested paths so plans and selection strategies reference them by simple names like `score` or `itemRef`.

When `fields` is omitted, the array elements are stored as-is (raw JSON objects). Selection strategies still work but must use gjson paths to access nested fields.

### Header Extraction

A rule with `header:` in place of `path:` reads a response header:

```yaml
response:
  extract:
    cartId: "id"
    cartUrl:
      header: Location
    rateLimitRemaining:
      header: RateLimit-Remaining
    requestId:
      header: X-Request-Id
      optional: true
```

- **Names match in any case,** and a header sent more than once gives its values joined with `, `.
- **Typed like the output.** A header value is a string. For an output the graph declares `integer`, `float`, or `boolean`, it is converted, so a predicate such as `rateLimitRemaining > 5` compares numbers. A value that doesn't parse stays a string.
- **`optional:` and `default:`** work as they do for a path. A missing header without either fails the step with `extract header "requestId" (X-Request-Id) not found in response`.
- **No body needed.** A template whose rules all read headers extracts from any response, a `204 No Content` included. A rule that reads the body still needs a JSON body.
- **Archived like any output.** A header value, such as a session token an API returns in a header, is kept in the run archive unless it is a configured credential, as a value from the body is.
- **One source per rule.** A rule takes `path` or `header`, not both, and a header rule takes no `fields`.

### Path Syntax

Extraction paths use [gjson](https://github.com/tidwall/gjson) syntax with some normalization:

| Path | Extracts | Notes |
|------|----------|-------|
| `"id"` | `{"id": 42}` -> `42` | Simple field |
| `"customer.email"` | `{"customer": {"email": "a@b.com"}}` -> `"a@b.com"` | Nested field |
| `"items.0.name"` | `{"items": [{"name": "Widget"}]}` -> `"Widget"` | Array index |
| `"$"` | entire body | Extracts the whole response as-is |

AAT normalizes paths before evaluation:

- Leading `$.` is stripped: `$.customer.email` becomes `customer.email`
- Lone `$` returns the entire response body
- Bracket notation is converted: `[0]` becomes `.0`

So `$.items[0].name`, `items[0].name`, and `items.0.name` all work equivalently.

Counts and queries are gjson syntax too, and save a transform:

```yaml
response:
  extract:
    lineCount: 'lines.#'                               # how many elements
    openOrderIds: 'orders.#(status=="open")#.id'       # the id of every order whose status is "open"
    firstOpenOrderId: 'orders.#(status=="open").id'    # the first one only
    openOrderCount: 'orders.#(status=="open")#|#'      # how many there are
    unshippedCount: 'orders.#(shippedAt==~null)#|#'    # shippedAt is null or missing
```

- **`#(…)#` returns every match, and `#(…)` the first.** A query can compare with `==`, `!=`, `<`, `<=`, `>`, `>=`, and `%` (a `*` pattern).
- **Null takes `~null`.** `shippedAt==null` compares against the string `null`, so it never matches a JSON `null`, and a count built on it is always 0. `==~null` matches a field that is null or missing, `!=~null` one that is present and not null, and `==~*` one that is present.

### Extraction Errors

If an extract path doesn't match anything in the response:

```
extract path "orderId" (id) not found in response; mark the rule optional: true or give it a default
```

Rules that read the body need it to be valid JSON; [header rules](#header-extraction) don't. A non-JSON body produces:

```
response body is not valid JSON
```

Mark an output `optional: true` (object form) when the response may leave it out; a missing path then omits the output instead of failing the step:

```yaml
response:
  extract:
    trackingNumber:
      path: "shipment.tracking"
      optional: true
```

Give a rule a `default:` instead when the output should always have a value, even where the response leaves the field out or sends `null`:

```yaml
response:
  extract:
    nextCursor:
      path: "meta.after"
      default: ""          # the last page sends "after": null
    lineCount:
      path: "lines.#"
      default: 0           # a response with no lines array
```

- **Missing or null.** `default:` applies when the path is missing or holds `null`. `optional: true` applies only when it's missing, and leaves the output out. A rule takes one of them, not both.
- **Written as the output.** The default is the output's value as written. With `fields`, it must be a list, usually `[]`, and isn't mapped through `fields`.
- **Checked.** `aat validate` reports a default whose shape doesn't fit the graph output's type, such as a single value for a `string[]` output.
- **No `null` default.** A default of `null` reads as no default; use `optional: true` to leave the output out.

Extraction, and any `transform`, runs only for responses with status below 400. An error response produces no outputs, unless the template says where its body holds something the refusal created.

### A Refusal That Creates Something

Some APIs create a resource even when they refuse the request. Stripe answers a declined confirmation with a 402 and still makes the PaymentIntent, in `requires_payment_method`, which it returns inside the error:

```json
{"error": {"code": "card_declined", "message": "Your card was declined.",
           "payment_intent": {"id": "pi_3Ul0...", "status": "requires_payment_method", "amount": 1500}}}
```

Name that object with `response.refusedResource`:

```yaml
response:
  refusedResource: error.payment_intent
  extract:
    paymentIntentId: id
    status: status
```

When a step on this template gets a failing status and the body holds an object at that path, AAT reads the step's outputs from that object, with the same extract rules and transform a success uses. Header rules still read the refused response's headers. Then:

- **Cleanup.** The step stores the outputs and registers its node's [cleanup pairing](graphs.md#cleanup), so the resource is released by its own id. This holds whether the plan expected the refusal (an [`expectFailure`](plans.md#negative-testing-expectfailure) step, a [fuzz](fuzzing.md) case) or not, so a decline the plan didn't expect doesn't leave the resource to fail a later run.
- **Later steps.** A later step can read the outputs, as in `from: decline.paymentIntentId`.
- **Assertions.** The step's own assertions still read the error body, such as a `fieldEquals` on `error.code`, because they check what the refusal said.
- **Pass or fail.** The step passes or fails as it would without the outputs.

A body without an object at the path created nothing, and the step stores no outputs, as before. One with an object there whose outputs can't be read fails the step with an error, as a success's would: `reading the resource the refused request created, at error.payment_intent: extract path "paymentIntentId" (id) not found in response`. The [run archive](archives.md) records the path on the step as `refusedResource`. `aat validate` rejects a `refusedResource` that names the whole body, or a template that has neither `extract` rules nor a `transform` to read it by.

## Lua Transforms

Some APIs return complex structures where extracted outputs need post-processing — for example, responses that separate reference data from main results, requiring client-side joins to assemble complete records.

The `response.transform` field takes an inline Lua script that post-processes the extracted outputs before they're stored. The script receives the extracted outputs as the `outputs` table, can query the raw response body with `json_path()`, and returns the table to store.

```yaml
response:
  extract:
    results:
      path: "data.results"
      fields:
        resultId: "id"
        categoryRef: "refs.category"
  transform: |
    -- Resolve category references from the raw response
    local categories = json_path("data.categories")
    if not categories then return outputs end
    -- ... enrich results with resolved category data ...
    return outputs
```

See [Lua Transforms](lua-transforms.md) for the runtime, the available globals and libraries, type conversion, and worked examples.

## Header Merge Order

When a request is built, headers come from multiple sources and are merged in this order. A later value replaces an earlier one with the same name, whatever the case of the name:

1. **Environment headers** — static headers from the environment file's `headers` section
2. **Plan headers** — the plan's top-level `headers` (see [Plans: Plan-Level Auth and Headers](plans.md#plan-level-auth-and-headers))
3. **Template headers** — the template's `request.headers`
4. **Auth credential** — `Authorization`, or the API key header, from the effective auth
5. **Overlay headers** — top-level `headers` from `.aat-overrides.yaml`, then from the `--overlay` file

You can set common headers like `Accept` in the environment and add per-operation headers such as `Content-Type` in the template. A template header replaces an environment or plan header, but never the credential or a header an overlay sets. For nodes that an override routes elsewhere, see [Environments: Custom Headers](environments.md#custom-headers).

## Common Patterns

### GET with Path Parameter

```yaml
adapter: getProduct
request:
  method: GET
  path: /products/{{productId}}
  headers:
    Accept: application/json
response:
  extract:
    productId: "id"
    productName: "name"
```

### GET with Query Parameters (Array Response)

```yaml
adapter: listProducts
request:
  method: GET
  path: /products?category={{category}}&limit={{maxResults}}
  headers:
    Accept: application/json
response:
  extract:
    products:
      path: "data.products"
      fields:
        productId: "id"
        name: "name"
        price: "pricing.retail"
```

Query parameters are part of the path string, and AAT URL-encodes each value it substitutes after the `?`. The `fields` section transforms each array element so downstream selection strategies can reference `productId`, `name`, etc. by name.

### POST with JSON Body

```yaml
adapter: createOrder
request:
  method: POST
  path: /orders
  headers:
    Content-Type: application/json
    Accept: application/json
  body: |
    {
      "productId": "{{productId}}",
      "quantity": {{quantity}},
      "currency": "{{currency}}"
    }
response:
  extract:
    orderId: "id"
    orderStatus: "status"
    totalAmount: "total.amount"
```

### DELETE with No Response Body

```yaml
adapter: cancelOrder
request:
  method: DELETE
  path: /orders/{{orderId}}
  headers:
    Accept: application/json
response: {}
```

When there's nothing to extract, use an empty response object.

### Idempotency Key Header

Give the node an optional input whose default generates a key, and send the header only when the input has a value:

```yaml
# graph.yaml, on the node's inputs
- name: requestKey
  type: string
  optional: true
  default: "{{uuid}}"
```

```yaml
adapter: createOrder
request:
  method: POST
  path: /orders
  headers:
    Content-Type: application/json
    Idempotency-Key: "{{requestKey}}"
  body: |
    {"cartId": "{{cartId}}"}
response:
  extract:
    orderId: orderId
```

A retried step resends the same key, since a step's inputs are resolved once. To replay the request on purpose, give a later step `requestKey: {fromInput: createOrder.requestKey}`. A header whose whole value is one placeholder isn't sent when the input has no value, and a cleanup step takes its inputs only from earlier outputs, not from graph defaults, so a node that runs as a cleanup sends no key. See [Generated Values and Timestamps](value-flow.md#generated-values-and-timestamps).

## Validation

Use `aat validate graph` with `--templates` to check templates against the graph:

```bash
aat validate graph --graph graph.yaml --templates templates/
```

This catches:

- **Graph output not extracted by template** — the node declares an output but the template has no extract entry, so the output will be nil at runtime
- **Template extracts undeclared output** — the template extracts a key the graph doesn't declare (dead extraction, likely a typo)
- **Element field mismatch** — for array outputs, the template's `fields` keys should match the graph's `elementFields` names

This check also runs automatically at the start of `aat run`, so mismatches are caught before any API calls are made.

See [Validation](validation.md) for the full reference covering all validation subcommands.

## Schema Reference

```yaml
adapter: <name>              # required — must match a graph node's adapter field
protocol: http               # optional — defaults to "http"

request:
  method: <HTTP method>      # required — GET, POST, PUT, DELETE, PATCH
  path: <path>               # required — URL path (appended to environment base URL)
  headers:                   # optional — request headers
    Header-Name: value       #   supports {{placeholder}} substitution
  body: |                    # optional — request body (typically for POST/PUT)
    template with {{placeholders}}, {{?conditionals}}, and {{#iterations}}
  form:                      # optional — a form-encoded body, in place of body
    field: "{{input}}"       #   left out when the input has no value
    nested:                  #   bracketed keys: nested[key]=value
      key: value

response:
  extract:                   # optional — output extraction rules
    scalarOutput: "path"     #   scalar: bare gjson path string
    arrayOutput:             #   array with element transformation:
      path: "path.to.array"  #     gjson path to the array in response
      fields:                #     element field mappings
        logicalName: "path"  #       logical name -> gjson path within element
    maybeOutput:             #   object form with optional: a missing path omits the output
      path: "path.to.field"
      optional: true
    defaultedOutput:         #   object form with default: a missing or null path takes the default
      path: "path.to.field"
      default: ""
    headerOutput:            #   object form with header: a response header in place of a body path
      header: "X-Request-Id"
  transform: |               # optional — Lua post-processing script
    -- receives `outputs` table and `json_path()` function
    return outputs
  refusedResource: "error.payment_intent"  # optional — where a refusal's error body holds what it
                                           #   created all the same; outputs are read from it
```

<!-- Source: `adapter/template.go`, `adapter/lua.go`. -->
