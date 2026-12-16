package routes

import (
	"bytes"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/devforth/fiatless/application/backend/internal/apperr"
)

// Text a caller names and a reader is shown. maxLength counts characters, as the spec's maxLength and a varchar column do.
func PlainValue(value string, maxLength int) error {
	if value == "" || value != strings.TrimSpace(value) || utf8.RuneCountInString(value) > maxLength {
		return errors.New("value is missing, padded, or too long")
	}
	if !utf8.ValidString(value) {
		return errors.New("value is not UTF-8")
	}
	for _, character := range value {
		// Cf holds the bidi controls and the zero-width characters, which reorder or hide what a reader sees. A JSON
		// decoder reads bytes that are not UTF-8 and a lone surrogate as U+FFFD, so two such values would be one.
		if character == utf8.RuneError || unicode.In(character, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return errors.New("value contains a control, format, separator or replacement character")
		}
	}
	return nil
}

// A call's one query parameter: as on the merchant API, a malformed pair, another key or the key twice is refused.
func QueryValue(r *http.Request, name string) (string, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "", apperr.FieldE(name, "invalid query string", err)
	}
	for key, entries := range values {
		if key != name || len(entries) != 1 {
			return "", apperr.FieldE(name, "the query takes "+name+" once and nothing else", nil)
		}
	}
	return values.Get(name), nil
}

func invalidBody(cause error) error {
	return apperr.E(apperr.Invalid, "invalid request body", cause)
}

// dst is a pointer to a pointer so JSON null leaves it nil; unknown fields are refused, never dropped. As the merchant
// API's bodies: JSON only, and nothing after the value.
func DecodeJSON(r *http.Request, dst any) error {
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		return apperr.E(apperr.UnsupportedMediaType, "Content-Type must be application/json", err)
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return invalidBody(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return invalidBody(err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("unexpected trailing JSON value")
		}
		return invalidBody(err)
	}
	if err := RefuseAmbiguousMembers(body, dst); err != nil {
		return invalidBody(err)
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
