package routes

import (
	"encoding/json"
	"net/http"
	"strconv"

	"fiatless/internal/apperr"
)

// Request decoding. The public error names the Go field the value used to be
// decoded into, as httpin's did, so the bodies clients see are unchanged.

func invalidField(field string, cause error) error {
	return apperr.E(apperr.Invalid, "invalid request field: "+field, cause)
}

// QueryBool reads an optional boolean query parameter; absent means false.
func QueryBool(r *http.Request, key, field string) (bool, error) {
	values := r.URL.Query()[key]
	if len(values) == 0 {
		return false, nil
	}
	value, err := strconv.ParseBool(values[0])
	if err != nil {
		return false, invalidField(field, err)
	}
	return value, nil
}

// PathInt64 reads a numeric path segment.
func PathInt64(r *http.Request, key, field string) (int64, error) {
	value, err := strconv.ParseInt(r.PathValue(key), 10, 64)
	if err != nil {
		return 0, invalidField(field, err)
	}
	return value, nil
}

// DecodeJSON decodes the request body into dst, a pointer to a pointer so a
// JSON null leaves it nil. Unknown fields are rejected: a typo'd field fails
// loudly instead of being silently dropped, which for a discriminator such as
// token-vs-native could otherwise change what gets sent.
func DecodeJSON(r *http.Request, dst any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return invalidField("Payload", err)
	}
	return nil
}
