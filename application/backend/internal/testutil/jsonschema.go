package testutil

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

// A decoded OpenAPI 3.1 document, for strict validation of decoded JSON values against its schemas.
type OpenAPIDocument struct {
	Root map[string]any
}

// A relative path is taken from the backend directory, e.g. "api/fiatless-v1.yaml".
func LoadOpenAPIDocument(path string) (OpenAPIDocument, error) {
	if !filepath.IsAbs(path) {
		dir, err := backendDir()
		if err != nil {
			return OpenAPIDocument{}, err
		}
		path = filepath.Join(dir, path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return OpenAPIDocument{}, err
	}
	var root map[string]any
	if err := yaml.Unmarshal(raw, &root); err != nil {
		return OpenAPIDocument{}, fmt.Errorf("decode %s: %w", path, err)
	}
	return OpenAPIDocument{Root: root}, nil
}

// Follows a node's $ref chain, e.g. a response that points at #/components/responses/BadRequest.
func (d OpenAPIDocument) Resolve(node map[string]any) (map[string]any, error) {
	for range 32 {
		ref, ok := node["$ref"]
		if !ok {
			return node, nil
		}
		target, err := d.pointer(ref)
		if err != nil {
			return nil, err
		}
		node = target
	}
	return nil, fmt.Errorf("$ref chain is longer than 32 hops")
}

func (d OpenAPIDocument) pointer(ref any) (map[string]any, error) {
	text, ok := ref.(string)
	if !ok || !strings.HasPrefix(text, "#/") {
		return nil, fmt.Errorf("only local $refs are supported, got %v", ref)
	}
	var current any = d.Root
	for part := range strings.SplitSeq(strings.TrimPrefix(text, "#/"), "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		object, ok := current.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("cannot resolve %s", text)
		}
		if current, ok = object[part]; !ok {
			return nil, fmt.Errorf("cannot resolve %s", text)
		}
	}
	target, ok := current.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s is not a schema object", text)
	}
	return target, nil
}

// Where the schema under test joins the document, so its $refs reach the components.
const schemaUnderTest = "x-schema-under-test"

// Nil for a value the schema takes; otherwise what does not fit, or what is wrong with the schema.
func (d OpenAPIDocument) Validate(value any, schema map[string]any, path string) []string {
	document := maps.Clone(d.Root)
	document[schemaUnderTest] = schema
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.AssertFormat()
	compiler.RegisterVocabulary(&jsonschema.Vocabulary{URL: "urn:schema-words", Compile: checkSchemaWords})
	compiler.AssertVocabs()
	err := compiler.AddResource("urn:openapi", document)
	if err == nil {
		var compiled *jsonschema.Schema
		if compiled, err = compiler.Compile("urn:openapi#/" + schemaUnderTest); err == nil {
			err = compiled.Validate(value)
		}
	}
	if err != nil {
		return []string{path + ": " + err.Error()}
	}
	return nil
}

var (
	schemaKeywords = strings.Fields(`$ref type enum const format pattern minLength maxLength minimum maximum required
		properties additionalProperties minProperties items minItems maxItems uniqueItems allOf anyOf oneOf title summary
		description example examples default deprecated readOnly writeOnly $comment`)
	schemaFormats = []string{"uuid", "date-time", "uri"}
)

// The library skips a keyword or a format it does not know, so a misspelled one would check nothing.
func checkSchemaWords(_ *jsonschema.CompilerContext, schema map[string]any) (jsonschema.SchemaExt, error) {
	if _, document := schema[schemaUnderTest]; document {
		return nil, nil
	}
	for word := range schema {
		if !slices.Contains(schemaKeywords, word) && !strings.HasPrefix(word, "x-") {
			return nil, fmt.Errorf("unsupported keyword %q", word)
		}
	}
	if format, ok := schema["format"]; ok && !slices.Contains(schemaFormats, fmt.Sprint(format)) {
		return nil, fmt.Errorf("unsupported format %v", format)
	}
	return nil, nil
}
