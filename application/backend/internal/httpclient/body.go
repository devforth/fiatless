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

// Ceiling refuses body by name once more than limit bytes of it are read: a reader that buffers a whole answer
// (go-ethereum's) is held to limit, counted after the transport inflated it.
func Ceiling(body io.ReadCloser, limit int64) io.ReadCloser {
	return &ceilingBody{ReadCloser: body, left: limit, limit: limit}
}

type ceilingBody struct {
	io.ReadCloser
	left, limit int64
}

func (b *ceilingBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		// One byte more tells a body that ends at the limit from one that runs past it.
		var probe [1]byte
		if n, err := b.ReadCloser.Read(probe[:]); n == 0 {
			return 0, err
		}
		return 0, fmt.Errorf("%w: more than %d bytes", ErrResponseTooLarge, b.limit)
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	return n, err
}

var ErrTooManyRows = errors.New("response lists more rows than were asked for")

// DecodeRows refuses an array past limit before decoding the rest: a large body of empty rows multiplies into
// gigabytes once decoded.
func DecodeRows[T any](raw []byte, limit int) ([]T, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil {
		return nil, fmt.Errorf("want a JSON array: %w", err)
	}
	if token != json.Delim('[') {
		return nil, fmt.Errorf("want a JSON array, got %s", jsonKind(token))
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

// The kind alone: a provider's string, such as an error page that echoes the request's URL, reaches last_error.
func jsonKind(token json.Token) string {
	switch token.(type) {
	case json.Delim:
		return "an object"
	case string:
		return "a string"
	case float64, json.Number:
		return "a number"
	case bool:
		return "a boolean"
	}
	return "null"
}
