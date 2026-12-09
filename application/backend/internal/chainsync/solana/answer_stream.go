package solana

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"io"
	"math"

	"github.com/devforth/fiatless/application/backend/pkg/httpclient"
)

// httpclient.JSONStream's reading on encoding/json/jsontext, which reads the protocol's largest block in 6.5 s where
// encoding/json's Decoder takes about 16 (round 30 bake-off); every value still decodes with encoding/json.
type answerStream struct {
	decoder *jsontext.Decoder
	window  *answerWindow
	// The most bytes one token, value or run of whitespace may span.
	valueLimit int64
	// The last call was a peek, which stands past the whitespace before the next value, as encoding/json's More does.
	peeked bool
}

func newAnswerStream(body io.Reader, valueLimit int64) *answerStream {
	window := &answerWindow{reader: body}
	// encoding/json's leniency, so the reader refuses nothing the old one read.
	decoder := jsontext.NewDecoder(window, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	return &answerStream{decoder: decoder, window: window, valueLimit: valueLimit}
}

// A kind of 0 is a read error, which the next read returns.
func (s *answerStream) peek() jsontext.Kind {
	s.limit()
	kind := s.decoder.PeekKind()
	s.peeked = true
	return kind
}

// Token reads the next token as encoding/json names it: a Delim, nil for null, else its text.
func (s *answerStream) Token() (json.Token, error) {
	s.limit()
	token, err := s.decoder.ReadToken()
	if err != nil {
		return nil, err
	}
	switch kind := token.Kind(); kind {
	case 'n':
		return nil, nil
	case '{', '}', '[', ']':
		return json.Delim(kind), nil
	}
	return token.String(), nil
}

// Raw reads the next value, a copy the caller may keep.
func (s *answerStream) Raw() (json.RawMessage, error) {
	s.limit()
	value, err := s.decoder.ReadValue()
	if err != nil {
		return nil, err
	}
	return bytes.Clone(value), nil
}

// Decode reads the next value into v.
func (s *answerStream) Decode(v any) error {
	s.limit()
	value, err := s.decoder.ReadValue()
	if err != nil {
		return err
	}
	return json.Unmarshal(value, v)
}

// Open reads the next token, which must be want.
func (s *answerStream) Open(want json.Delim) error {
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
func (s *answerStream) Fields(field func(key string) error) error {
	for s.peek() == '"' {
		token, err := s.Token()
		if err != nil {
			return err
		}
		key, _ := token.(string)
		if err := field(key); err != nil {
			return err
		}
	}
	return s.Open(json.Delim('}'))
}

// Array reads the next value, an array or null (none).
func (s *answerStream) Array(element func() error) error {
	token, err := s.Token()
	if err != nil || token == nil {
		return err
	}
	if token != json.Delim('[') {
		return fmt.Errorf("want an array, got %v", token)
	}
	for kind := s.peek(); kind != ']' && kind != 0; kind = s.peek() {
		if err := element(); err != nil {
			return err
		}
	}
	return s.Open(json.Delim(']'))
}

// Skip reads past the next value a token at a time, holding no more than one token of it.
func (s *answerStream) Skip() error {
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

// Every read arms the window a value limit past where encoding/json's offset would stand, so the limits are
// httpclient.JSONStream's: after a peek, past the whitespace it read.
func (s *answerStream) limit() {
	start := s.decoder.InputOffset()
	if s.peeked {
		unread := s.decoder.UnreadBuffer()
		start += int64(len(unread) - len(bytes.TrimLeft(unread, " \t\r\n")))
	}
	s.peeked = false
	s.window.stop = start + min(s.valueLimit, math.MaxInt64-start)
}

// Refuses a read past stop, so the decoder never buffers a value past its limit.
type answerWindow struct {
	reader     io.Reader
	read, stop int64
}

func (w *answerWindow) Read(p []byte) (int, error) {
	if w.read >= w.stop {
		return 0, fmt.Errorf("%w: a value runs past byte %d of the answer", httpclient.ErrElementTooLarge, w.stop)
	}
	if remaining := w.stop - w.read; int64(len(p)) > remaining {
		p = p[:remaining]
	}
	read, err := w.reader.Read(p)
	w.read += int64(read)
	return read, err
}
