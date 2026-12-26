package httpclient

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
)

// A value of a streamed answer larger than its caller allows: no valid answer holds one.
var ErrElementTooLarge = fmt.Errorf("%w: one value in it is larger than any valid answer holds", ErrResponseTooLarge)

// JSONStream reads a document a value at a time, so an answer of any size is held one value at a time.
type JSONStream struct {
	decoder *json.Decoder
	window  *window
	// The most bytes one token, decoded value or run of whitespace may span.
	valueLimit int64
	// What was read since Value began, and whether its last token was null.
	reads int
	null  bool
}

func NewJSONStream(body io.Reader, valueLimit int64) *JSONStream {
	window := &window{reader: body}
	return &JSONStream{decoder: json.NewDecoder(window), window: window, valueLimit: valueLimit}
}

// More reports whether the array or object has another value. A refusal sticks, so the next read returns it.
func (s *JSONStream) More() bool {
	s.limit()
	return s.decoder.More()
}

func (s *JSONStream) Token() (json.Token, error) {
	s.limit()
	token, err := s.decoder.Token()
	s.reads, s.null = s.reads+1, err == nil && token == nil
	return token, err
}

// Decode reads the next value into v.
func (s *JSONStream) Decode(v any) error {
	s.limit()
	err := s.decoder.Decode(v)
	raw, ok := v.(*json.RawMessage)
	s.reads, s.null = s.reads+1, ok && string(*raw) == "null"
	return err
}

// Value has read take the next value, and reports whether it was null.
func (s *JSONStream) Value(read func(*JSONStream) error) (null bool, err error) {
	s.reads, s.null = 0, false
	err = read(s)
	return s.reads == 1 && s.null, err
}

// Open reads the next token, which must be want.
func (s *JSONStream) Open(want json.Delim) error {
	token, err := s.Token()
	if err != nil {
		return err
	}
	if token != want {
		return fmt.Errorf("want %v, got %v", want, token)
	}
	return nil
}

// Fields reads the rest of an object whose '{' was read; field must read its key's value.
func (s *JSONStream) Fields(field func(key string) error) error {
	for s.More() {
		token, err := s.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		if !ok {
			return fmt.Errorf("want an object key, got %v", token)
		}
		if err := field(key); err != nil {
			return err
		}
	}
	return s.Open(json.Delim('}'))
}

// Array reads the next value, an array or null (none).
func (s *JSONStream) Array(element func() error) error {
	token, err := s.Token()
	if err != nil || token == nil {
		return err
	}
	if token != json.Delim('[') {
		return fmt.Errorf("want an array, got %v", token)
	}
	return s.Elements(element)
}

// Elements reads the rest of an array whose '[' was read.
func (s *JSONStream) Elements(element func() error) error {
	for s.More() {
		if err := element(); err != nil {
			return err
		}
	}
	return s.Open(json.Delim(']'))
}

// Skip reads past the next value, holding no more than one token of it.
func (s *JSONStream) Skip() error {
	depth := 0
	for {
		token, err := s.Token()
		if err != nil {
			return err
		}
		switch token {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth == 0 {
			return nil
		}
	}
}

// Every read arms the window a value limit past where the decoder stands: what the last read buffered ahead
// lies inside this window too, so nothing past the limit is ever held.
func (s *JSONStream) limit() {
	start := s.decoder.InputOffset()
	s.window.stop = start + min(s.valueLimit, math.MaxInt64-start)
}

// Refuses a read past stop, so the decoder never buffers a value past its limit.
type window struct {
	reader io.Reader
	read   int64
	stop   int64
}

func (w *window) Read(p []byte) (int, error) {
	if w.read >= w.stop {
		return 0, fmt.Errorf("%w: a value runs past byte %d of the answer", ErrElementTooLarge, w.stop)
	}
	if remaining := w.stop - w.read; int64(len(p)) > remaining {
		p = p[:remaining]
	}
	read, err := w.reader.Read(p)
	w.read += int64(read)
	return read, err
}
