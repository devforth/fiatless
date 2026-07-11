package utils

import (
	"encoding/json"
	"fmt"
	"net/http"

	"golang.org/x/crypto/sha3"
)

func GetFunctionSelector(signature string) []byte {
	hasher := sha3.NewLegacyKeccak256()
	hasher.Write([]byte(signature))
	hash := hasher.Sum(nil)
	return hash[:4]
}

func DecodeJSON(r *http.Request, dst any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields() // Prevent unknown fields
	return decoder.Decode(dst)
}

// RespondWithJSON marshals payload and writes it with the given status. It
// buffers the body BEFORE writing the status, so an encode failure returns an
// error with no bytes on the wire (the caller can still produce a clean 500). A
// post-header write failure is returned too, but at that point the status is
// already sent so callers must treat it as log-only.
func RespondWithJSON(w http.ResponseWriter, code int, payload any) error {
	buf, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode response: %w", err) // headers not yet written
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, err = w.Write(buf)
	return err // write failure is log-only; status already sent
}

// RespondWithError writes the shared error body: a safe message plus the request
// ID for correlation. The encode error is intentionally ignored — there is
// nothing useful left to do once an error response itself fails to serialize.
func RespondWithError(w http.ResponseWriter, code int, message, requestID string) {
	_ = RespondWithJSON(w, code, map[string]string{
		"error":      message,
		"request_id": requestID,
	})
}
