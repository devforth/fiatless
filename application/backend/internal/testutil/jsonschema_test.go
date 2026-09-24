package testutil

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestOpenAPIValidateNamesThePathAndTheRule(t *testing.T) {
	doc := OpenAPIDocument{Root: map[string]any{"components": map[string]any{"schemas": map[string]any{
		"Status": map[string]any{"type": "string", "enum": []any{"queued", "active"}},
	}}}}
	closed := map[string]any{
		"type": "object", "additionalProperties": false, "required": []any{"id"},
		"properties": map[string]any{"id": map[string]any{"type": "string"}, "note": map[string]any{}},
	}
	nullable := []any{map[string]any{"type": "string"}, map[string]any{"type": "null"}}
	cases := []struct {
		name   string
		schema map[string]any
		good   string
		bad    string
		want   string
	}{
		{"type", map[string]any{"type": "string"}, `"a"`, `1`, `$: type: 1 is not string`},
		{"integer", map[string]any{"type": "integer"}, `2`, `1.5`, `$: type: 1.5 is not integer`},
		{"nullable type", map[string]any{"type": []any{"string", "null"}}, `null`, `true`, `$: type: true is not string or null`},
		{"enum through $ref", map[string]any{"$ref": "#/components/schemas/Status"}, `"active"`, `"bogus"`,
			`$: enum: "bogus" is not one of ["queued","active"]`},
		{"enum is typed", map[string]any{"enum": []any{1}}, `1`, `"1"`, `$: enum: "1" is not one of [1]`},
		{"const", map[string]any{"const": "withdrawal"}, `"withdrawal"`, `"wallet"`, `$: const: "wallet" is not "withdrawal"`},
		{"uuid", map[string]any{"format": "uuid"}, `"0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f"`,
			`"0b6f3a527c1d4a8e9f102d3c4b5a6e7f"`, `$: format: "0b6f3a527c1d4a8e9f102d3c4b5a6e7f" is not a uuid`},
		{"date-time", map[string]any{"format": "date-time"}, `"2026-09-24T10:00:00.123456Z"`, `"2026-09-24 10:00"`,
			`$: format: "2026-09-24 10:00" is not an RFC 3339 date-time`},
		{"uri", map[string]any{"format": "uri"}, `"https://shop.example/hooks"`, `"/hooks"`, `$: format: "/hooks" is not an absolute URI`},
		{"pattern", map[string]any{"pattern": "^[a-z_]+$"}, `"endpoint_gone"`, `"Gone"`, `$: pattern: "Gone" does not match ^[a-z_]+$`},
		{"minLength", map[string]any{"minLength": 1}, `"x"`, `""`, `$: minLength: "" has 0 characters, limit 1`},
		{"maxLength", map[string]any{"maxLength": 2}, `"xy"`, `"xyz"`, `$: maxLength: "xyz" has 3 characters, limit 2`},
		{"minimum", map[string]any{"minimum": 100}, `100`, `99`, `$: minimum: 99 is beyond 100`},
		{"maximum", map[string]any{"maximum": 599}, `599`, `600`, `$: maximum: 600 is beyond 599`},
		{"required", closed, `{"id":"a"}`, `{"note":1}`, `$: required: missing property "id"`},
		{"closed object", closed, `{"id":"a","note":null}`, `{"id":"a","extra":1}`, `$: additionalProperties: unexpected property "extra"`},
		{"open object", map[string]any{"additionalProperties": map[string]any{"type": "integer"}}, `{"a":1}`, `{"a":"1"}`,
			`$.a: type: "1" is not integer`},
		{"nested path", map[string]any{"properties": map[string]any{"data": map[string]any{
			"items": map[string]any{"properties": map[string]any{"id": map[string]any{"format": "uuid"}}},
		}}}, `{"data":[{"id":"0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f"}]}`, `{"data":[{"id":"0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f"},{"id":"x"}]}`,
			`$.data[1].id: format: "x" is not a uuid`},
		{"minItems", map[string]any{"minItems": 1}, `[1]`, `[]`, `$: minItems: 0 items, limit 1`},
		{"maxItems", map[string]any{"maxItems": 1}, `[1]`, `[1,2]`, `$: maxItems: 2 items, limit 1`},
		{"uniqueItems", map[string]any{"uniqueItems": true}, `["a","b"]`, `["a","a"]`, `$: uniqueItems: items 0 and 1 are equal`},
		{"oneOf matches none", map[string]any{"oneOf": nullable}, `null`, `1`,
			`$: oneOf: matches no branch (branch 0: $: type: 1 is not string | branch 1: $: type: 1 is not null)`},
		{"oneOf matches two", map[string]any{"oneOf": []any{map[string]any{"type": "string"}, map[string]any{"minLength": 1}}},
			`""`, `"a"`, `$: oneOf: matches 2 branches, want exactly one`},
		{"anyOf", map[string]any{"anyOf": nullable}, `"a"`, `1`,
			`$: anyOf: matches no branch (branch 0: $: type: 1 is not string | branch 1: $: type: 1 is not null)`},
		// A closed branch knows only its own properties, as in JSON Schema.
		{"allOf", map[string]any{"allOf": []any{closed, map[string]any{"properties": map[string]any{"secret": map[string]any{}}}}},
			`{"id":"a"}`, `{"id":"a","secret":"s"}`, `$: additionalProperties: unexpected property "secret"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The good value first: a validator that refuses everything would pass the bad one.
			if problems := doc.Validate(schemaTestValue(t, tc.good), tc.schema, "$"); len(problems) != 0 {
				t.Fatalf("a valid value was refused: %q", problems)
			}
			if problems := doc.Validate(schemaTestValue(t, tc.bad), tc.schema, "$"); !reflect.DeepEqual(problems, []string{tc.want}) {
				t.Fatalf("problems = %q, want exactly %q", problems, tc.want)
			}
		})
	}

	for schema, want := range map[string]string{
		`{"$ref":"#/components/schemas/Missing"}`: `$: $ref: cannot resolve #/components/schemas/Missing`,
		`{"not":{"type":"null"}}`:                 `$: schema: unsupported keyword "not"`,
		`{"format":"email"}`:                      `$: format: "a" has unsupported format email`,
	} {
		var decoded map[string]any
		if err := json.Unmarshal([]byte(schema), &decoded); err != nil {
			t.Fatal(err)
		}
		if problems := doc.Validate("a", decoded, "$"); !reflect.DeepEqual(problems, []string{want}) {
			t.Errorf("schema %s: problems = %q, want exactly %q", schema, problems, want)
		}
	}
}

// The real spec loads by its backend-relative path and resolves its own $refs.
func TestOpenAPIValidateReadsTheRESTSpec(t *testing.T) {
	doc, err := LoadOpenAPIDocument("api/fiatless-v1.yaml")
	if err != nil {
		t.Fatal(err)
	}
	wallet := map[string]any{"$ref": "#/components/schemas/Wallet"}
	body := schemaTestValue(t, `{
		"id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f", "external_id": "8842",
		"network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3", "status": "queued",
		"address": null, "address_type": "p2tr", "routing_tag": null, "asset_ids": [],
		"history_sync": {"status": "pending", "completed_at": null, "failure": null},
		"failure": null, "created_at": "2026-09-24T10:00:00Z", "updated_at": "2026-09-24T10:00:00Z"}`)
	if problems := doc.Validate(body, wallet, "getWallet 200"); len(problems) != 0 {
		t.Fatalf("a well-formed wallet was refused: %q", problems)
	}
	body.(map[string]any)["status"] = "archived"
	want := []string{`getWallet 200.status: enum: "archived" is not one of ["queued","allocating","active","failed"]`}
	if problems := doc.Validate(body, wallet, "getWallet 200"); !reflect.DeepEqual(problems, want) {
		t.Fatalf("problems = %q, want %q", problems, want)
	}
}

func schemaTestValue(t *testing.T, text string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("decode %s: %v", text, err)
	}
	return value
}
