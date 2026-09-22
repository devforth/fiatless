package utils

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/ethereum/go-ethereum/crypto"
)

func GetFunctionSelector(signature string) []byte {
	return crypto.Keccak256([]byte(signature))[:4]
}

// Encodes before writing the status, so an encode error leaves nothing on the wire; a later write error is log-only.
func RespondWithJSON(w http.ResponseWriter, code int, payload any) error {
	buf, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode response: %w", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, err = w.Write(buf)
	return err
}

func RespondWithError(w http.ResponseWriter, code int, message, requestID string) {
	_ = RespondWithJSON(w, code, map[string]string{
		"error":      message,
		"request_id": requestID,
	})
}
