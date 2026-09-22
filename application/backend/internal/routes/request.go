package routes

import (
	"encoding/json"
	"net/http"
	"strconv"

	"fiatless/internal/apperr"
)

// The public error names the Go field, as httpin did, so client-visible bodies stay unchanged.

func invalidField(field string, cause error) error {
	return apperr.E(apperr.Invalid, "invalid request field: "+field, cause)
}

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

// dst is a pointer to a pointer so JSON null leaves it nil; unknown fields are refused, never dropped.
func DecodeJSON(r *http.Request, dst any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return invalidField("Payload", err)
	}
	return nil
}
