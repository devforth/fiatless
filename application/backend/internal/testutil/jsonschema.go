package testutil

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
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
	for _, part := range strings.Split(strings.TrimPrefix(text, "#/"), "/") {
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

// One "<path>: <rule>: <detail>" line per violation. An unsupported keyword is a violation, never skipped.
func (d OpenAPIDocument) Validate(value any, schema map[string]any, path string) []string {
	var problems []string
	d.check(value, schema, path, &problems, 0)
	return problems
}

var schemaAnnotations = map[string]bool{
	"description": true, "title": true, "summary": true, "example": true, "examples": true,
	"default": true, "deprecated": true, "readOnly": true, "writeOnly": true, "$comment": true,
}

var schemaUUIDText = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func (d OpenAPIDocument) check(value any, schema map[string]any, path string, problems *[]string, depth int) {
	fail := func(rule, format string, args ...any) {
		*problems = append(*problems, path+": "+rule+": "+fmt.Sprintf(format, args...))
	}
	if depth > 64 {
		fail("$ref", "schema recursion is deeper than 64")
		return
	}
	if ref, ok := schema["$ref"]; ok {
		target, err := d.pointer(ref)
		if err != nil {
			fail("$ref", "%v", err)
			return
		}
		d.check(value, target, path, problems, depth+1)
	}
	if rule, ok := schema["type"]; ok {
		types, ok := schemaTypeNames(rule)
		if !ok {
			fail("type", "unreadable type %v", rule)
			return
		}
		if !schemaHasType(value, types) {
			fail("type", "%s is not %s", schemaDescribe(value), strings.Join(types, " or "))
			return
		}
	}

	object, isObject := value.(map[string]any)
	array, isArray := value.([]any)
	text, isText := value.(string)
	number, isNumber := schemaNumber(value)
	for _, key := range schemaKeys(schema) {
		rule := schema[key]
		switch key {
		case "$ref", "type":
		case "enum":
			options, _ := rule.([]any)
			found := false
			for _, option := range options {
				found = found || schemaEqual(option, value)
			}
			if !found {
				fail("enum", "%s is not one of %s", schemaDescribe(value), schemaCompact(rule))
			}
		case "const":
			if !schemaEqual(rule, value) {
				fail("const", "%s is not %s", schemaDescribe(value), schemaCompact(rule))
			}
		case "format":
			if isText {
				if problem := schemaFormatProblem(rule, text); problem != "" {
					fail("format", "%s %s", schemaDescribe(value), problem)
				}
			}
		case "pattern":
			if isText {
				pattern, _ := rule.(string)
				if re, err := regexp.Compile(pattern); err != nil {
					fail("pattern", "invalid pattern %q", pattern)
				} else if !re.MatchString(text) {
					fail("pattern", "%s does not match %s", schemaDescribe(value), pattern)
				}
			}
		case "minLength", "maxLength":
			if isText {
				limit, _ := schemaNumber(rule)
				length := float64(utf8.RuneCountInString(text))
				if (key == "minLength" && length < limit) || (key == "maxLength" && length > limit) {
					fail(key, "%s has %v characters, limit %v", schemaDescribe(value), length, limit)
				}
			}
		case "minimum", "maximum":
			if isNumber {
				limit, _ := schemaNumber(rule)
				if (key == "minimum" && number < limit) || (key == "maximum" && number > limit) {
					fail(key, "%v is beyond %v", number, limit)
				}
			}
		case "required":
			if isObject {
				names, _ := rule.([]any)
				for _, name := range names {
					if _, ok := object[fmt.Sprint(name)]; !ok {
						fail("required", "missing property %q", name)
					}
				}
			}
		case "properties":
			if isObject {
				properties, _ := rule.(map[string]any)
				for _, name := range schemaKeys(object) {
					if property, ok := properties[name].(map[string]any); ok {
						d.check(object[name], property, path+"."+name, problems, depth+1)
					}
				}
			}
		case "additionalProperties":
			if isObject {
				properties, _ := schema["properties"].(map[string]any)
				for _, name := range schemaKeys(object) {
					if _, declared := properties[name]; declared {
						continue
					}
					switch extra := rule.(type) {
					case bool:
						if !extra {
							fail("additionalProperties", "unexpected property %q", name)
						}
					case map[string]any:
						d.check(object[name], extra, path+"."+name, problems, depth+1)
					}
				}
			}
		case "items":
			if isArray {
				items, _ := rule.(map[string]any)
				for i, item := range array {
					d.check(item, items, fmt.Sprintf("%s[%d]", path, i), problems, depth+1)
				}
			}
		case "minItems", "maxItems":
			if isArray {
				limit, _ := schemaNumber(rule)
				length := float64(len(array))
				if (key == "minItems" && length < limit) || (key == "maxItems" && length > limit) {
					fail(key, "%v items, limit %v", length, limit)
				}
			}
		case "uniqueItems":
			if isArray && rule == true {
				for i := range array {
					for j := i + 1; j < len(array); j++ {
						if schemaEqual(array[i], array[j]) {
							fail("uniqueItems", "items %d and %d are equal", i, j)
						}
					}
				}
			}
		case "allOf", "anyOf", "oneOf":
			branches, _ := rule.([]any)
			matched := 0
			var misses []string
			for i, branch := range branches {
				branchSchema, _ := branch.(map[string]any)
				var sub []string
				d.check(value, branchSchema, path, &sub, depth+1)
				if len(sub) == 0 {
					matched++
				} else if key == "allOf" {
					*problems = append(*problems, sub...)
				} else {
					misses = append(misses, fmt.Sprintf("branch %d: %s", i, strings.Join(sub, "; ")))
				}
			}
			if key == "anyOf" && matched == 0 {
				fail("anyOf", "matches no branch (%s)", strings.Join(misses, " | "))
			}
			if key == "oneOf" && matched != 1 {
				if matched == 0 {
					fail("oneOf", "matches no branch (%s)", strings.Join(misses, " | "))
				} else {
					fail("oneOf", "matches %d branches, want exactly one", matched)
				}
			}
		default:
			if !schemaAnnotations[key] && !strings.HasPrefix(key, "x-") {
				fail("schema", "unsupported keyword %q", key)
			}
		}
	}
}

func schemaFormatProblem(format any, text string) string {
	switch format {
	case "uuid":
		if !schemaUUIDText.MatchString(text) {
			return "is not a uuid"
		}
		if _, err := uuid.Parse(text); err != nil {
			return "is not a uuid"
		}
	case "date-time":
		if _, err := time.Parse(time.RFC3339Nano, text); err != nil {
			return "is not an RFC 3339 date-time"
		}
	case "uri":
		if parsed, err := url.Parse(text); err != nil || !parsed.IsAbs() {
			return "is not an absolute URI"
		}
	default:
		return fmt.Sprintf("has unsupported format %v", format)
	}
	return ""
}

func schemaTypeNames(rule any) ([]string, bool) {
	switch typed := rule.(type) {
	case string:
		return []string{typed}, true
	case []any:
		names := make([]string, 0, len(typed))
		for _, name := range typed {
			text, ok := name.(string)
			if !ok {
				return nil, false
			}
			names = append(names, text)
		}
		return names, true
	}
	return nil, false
}

func schemaHasType(value any, types []string) bool {
	for _, name := range types {
		switch name {
		case "null":
			if value == nil {
				return true
			}
		case "boolean":
			if _, ok := value.(bool); ok {
				return true
			}
		case "string":
			if _, ok := value.(string); ok {
				return true
			}
		case "object":
			if _, ok := value.(map[string]any); ok {
				return true
			}
		case "array":
			if _, ok := value.([]any); ok {
				return true
			}
		case "number":
			if _, ok := schemaNumber(value); ok {
				return true
			}
		case "integer":
			if number, ok := schemaNumber(value); ok && number == math.Trunc(number) {
				return true
			}
		}
	}
	return false
}

// Decoders hand numbers over as float64 (encoding/json), json.Number, or int (yaml.v3).
func schemaNumber(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case uint64:
		return float64(typed), true
	case json.Number:
		number, err := typed.Float64()
		return number, err == nil
	}
	return 0, false
}

// Typed equality: the string "1" never equals the number 1.
func schemaEqual(a, b any) bool {
	if x, ok := schemaNumber(a); ok {
		y, ok := schemaNumber(b)
		return ok && x == y
	}
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for key, item := range x {
			other, ok := y[key]
			if !ok || !schemaEqual(item, other) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !schemaEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	case string, bool, nil:
		return a == b
	}
	return false
}

func schemaDescribe(value any) string {
	switch typed := value.(type) {
	case nil:
		return "null"
	case string:
		return strconv.Quote(typed)
	case map[string]any:
		return "an object"
	case []any:
		return "an array"
	}
	return fmt.Sprint(value)
}

func schemaCompact(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(encoded)
}

func schemaKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
