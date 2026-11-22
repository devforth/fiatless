package routes

import (
	"bytes"
	"encoding"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"

	"fiatless/internal/apperr"
)

// The public error names the Go field, as httpin did, so client-visible bodies stay unchanged.

func invalidField(field string, cause error) error {
	return apperr.E(apperr.Invalid, "invalid request field: "+field, cause)
}

// Not r.URL.Query(): it drops a malformed pair, so a value the caller sent would read as absent.
func QueryBool(r *http.Request, key, field string) (bool, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return false, invalidField(field, err)
	}
	values := query[key]
	if len(values) == 0 {
		return false, nil
	}
	value, err := strconv.ParseBool(values[0])
	if err != nil {
		return false, invalidField(field, err)
	}
	return value, nil
}

// dst is a pointer to a pointer so JSON null leaves it nil; unknown fields are refused, never dropped.
func DecodeJSON(r *http.Request, dst any) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return invalidField("Payload", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return invalidField("Payload", err)
	}
	if err := RefuseAmbiguousMembers(body, dst); err != nil {
		return invalidField("Payload", err)
	}
	return nil
}

// encoding/json takes a member that matches a field only by case, and the last of two: a reader of the raw body, such
// as the console's audit, would see one value while the decoder applies another. Run it after a successful decode.
func RefuseAmbiguousMembers(body []byte, dst any) error {
	return checkMembers(json.NewDecoder(bytes.NewReader(body)), reflect.TypeOf(dst))
}

var (
	jsonUnmarshaler = reflect.TypeFor[json.Unmarshaler]()
	textUnmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()
)

func checkMembers(decoder *json.Decoder, target reflect.Type) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	for target != nil && target.Kind() == reflect.Pointer {
		target = target.Elem()
	}
	switch token {
	case json.Delim('{'):
		fields := jsonFields(target)
		seen := map[string]bool{}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			if seen[name] {
				return fmt.Errorf("member %q appears twice", name)
			}
			seen[name] = true
			var next reflect.Type
			if target != nil && target.Kind() == reflect.Map {
				next = target.Elem()
			} else if field, exact := fields[name]; exact {
				next = field
			} else {
				for known := range fields {
					if strings.EqualFold(known, name) {
						return fmt.Errorf("member %q differs from %q only by case", name, known)
					}
				}
			}
			if err := checkMembers(decoder, next); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	case json.Delim('['):
		var element reflect.Type
		if target != nil && (target.Kind() == reflect.Slice || target.Kind() == reflect.Array) {
			element = target.Elem()
		}
		for decoder.More() {
			if err := checkMembers(decoder, element); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	}
	return nil
}

// The member names encoding/json gives a struct's fields, promoted ones included; nil where it matches no fields.
func jsonFields(target reflect.Type) map[string]reflect.Type {
	if target == nil || target.Kind() != reflect.Struct || reflect.PointerTo(target).Implements(jsonUnmarshaler) ||
		reflect.PointerTo(target).Implements(textUnmarshaler) {
		return nil
	}
	fields := map[string]reflect.Type{}
	for index := range target.NumField() {
		field := target.Field(index)
		tag := field.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		embedded := field.Type
		if embedded.Kind() == reflect.Pointer {
			embedded = embedded.Elem()
		}
		if field.Anonymous && name == "" && embedded.Kind() == reflect.Struct {
			maps.Copy(fields, jsonFields(embedded))
			continue
		}
		if !field.IsExported() {
			continue
		}
		if name == "" {
			name = field.Name
		}
		fields[name] = field.Type
	}
	return fields
}
