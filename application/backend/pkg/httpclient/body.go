package httpclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Refuse, never truncate: a cut body decodes as malformed JSON and hides the reason.
var ErrResponseTooLarge = errors.New("response exceeded the size this client reads")

// ReadBody reads the whole body, or refuses it by name once it passes limit bytes.
func ReadBody(body io.Reader, limit int64) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(payload)) > limit {
		return nil, fmt.Errorf("%w: more than %d bytes", ErrResponseTooLarge, limit)
	}
	return payload, nil
}

var ErrTooManyRows = errors.New("response lists more rows than were asked for")

// DecodeRows refuses an array past limit before decoding the rest: a large body of empty rows multiplies into
// gigabytes once decoded.
func DecodeRows[T any](raw []byte, limit int) ([]T, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		return nil, fmt.Errorf("want a JSON array, got %v (%v)", token, err)
	}
	var rows []T
	for decoder.More() {
		if len(rows) == limit {
			return nil, fmt.Errorf("%w: more than %d", ErrTooManyRows, limit)
		}
		var row T
		if err := decoder.Decode(&row); err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	return rows, nil
}
