package httpclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Emits [e0,e1,...] for count elements without holding the document.
type generated struct {
	element func(index int) string
	count   int
	next    int
	pending string
	closed  bool
}

func (g *generated) Read(p []byte) (int, error) {
	if g.pending == "" {
		switch {
		case g.next == 0 && !g.closed && g.count >= 0:
			g.pending = "["
			if g.count == 0 {
				g.pending, g.closed = "[]", true
			}
		case g.closed:
			return 0, io.EOF
		default:
			g.pending = g.element(g.next - 1)
			if g.next > 1 {
				g.pending = "," + g.pending
			}
			if g.next == g.count {
				g.pending += "]"
				g.closed = true
			}
		}
		g.next++
	}
	read := copy(p, g.pending)
	g.pending = g.pending[read:]
	return read, nil
}

// Collected first: garbage a loaded host has not yet collected is no part of what the stream holds.
func liveHeap() uint64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}

// A 300 MiB answer is held an element at a time: what the decoder buffers never grows with the answer.
func TestAnAnswerOfAnySizeIsHeldOneElementAtATime(t *testing.T) {
	element := `{"keep":%d,"skip":"` + strings.Repeat("x", 4000) + `"}`
	body := &generated{count: 75_000, element: func(index int) string { return fmt.Sprintf(element, index) }}
	before := liveHeap()
	var peak uint64
	stream := NewJSONStream(body, 8<<10)
	if err := stream.Open('['); err != nil {
		t.Fatal(err)
	}
	read := 0
	err := stream.Elements(func() error {
		var row struct{ Keep int }
		if err := stream.Decode(&row); err != nil {
			return err
		}
		if row.Keep != read {
			return fmt.Errorf("element %d read as %d", read, row.Keep)
		}
		if read++; read%5000 == 0 {
			peak = max(peak, liveHeap())
		}
		return nil
	})
	if err != nil || read != body.count {
		t.Fatalf("read %d of %d elements: %v", read, body.count, err)
	}
	if grown := int64(peak) - int64(before); grown > 16<<20 {
		t.Fatalf("reading a 300 MiB answer grew the heap by %d MiB", grown>>20)
	}
}

// An endless run of one byte.
type filler byte

func (f filler) Read(p []byte) (int, error) {
	for index := range p {
		p[index] = byte(f)
	}
	return len(p), nil
}

// head, 64 MiB of fill and tail, generated as read: a broken node's answer far past any limit.
func broken(head string, fill byte, tail string) io.Reader {
	return io.MultiReader(strings.NewReader(head), io.LimitReader(filler(fill), 64<<20), strings.NewReader(tail))
}

// Reads body, an array of strings, at a 1 MiB limit, and what reading it allocated. A window that stops the
// decoder without refusing it leaves the read spinning, so it must return within a minute.
func readStrings(t *testing.T, body io.Reader) (uint64, error) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	done := make(chan error, 1)
	go func() {
		stream := NewJSONStream(body, 1<<20)
		err := stream.Open('[')
		if err == nil {
			err = stream.Elements(func() error { var value string; return stream.Decode(&value) })
		}
		done <- err
	}()
	select {
	case err := <-done:
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc, err
	case <-time.After(time.Minute):
		t.Fatal("reading a 64 MiB answer at a 1 MiB limit never returned")
		return 0, nil
	}
}

// Refused before it is held: a broken node's 64 MiB element costs no more than the limit.
func TestAnElementPastTheLimitIsRefusedBeforeItIsHeld(t *testing.T) {
	allocated, err := readStrings(t, broken(`["`, 'x', `"]`))
	if !errors.Is(err, ErrElementTooLarge) || !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("a 64 MiB element at a 1 MiB limit = %v, want the named refusal", err)
	}
	if allocated > 8<<20 {
		t.Fatalf("refusing it allocated %d MiB", allocated>>20)
	}
}

// Whitespace is held like a value: a broken node's 64 MiB of padding costs no more than the limit.
func TestPaddingIsHeldToTheValueLimit(t *testing.T) {
	for name, around := range map[string][2]string{
		"between values":         {`["a",`, `"b"]`},
		"before the closing one": {`["a"`, `]`},
	} {
		t.Run(name, func(t *testing.T) {
			allocated, err := readStrings(t, broken(around[0], ' ', around[1]))
			if !errors.Is(err, ErrElementTooLarge) {
				t.Errorf("64 MiB of whitespace at a 1 MiB limit = %v, want the named refusal", err)
			}
			if allocated > 8<<20 {
				t.Errorf("reading it allocated %d MiB", allocated>>20)
			}
		})
	}
}

// A value's limit counts it and the comma or colon before it, whatever came before: one at the limit is read,
// one byte more is not.
func TestAValueAtTheLimitIsReadAndOneByteMoreIsNot(t *testing.T) {
	for _, length := range []int{98, 99} {
		value := `"` + strings.Repeat("x", length) + `"`
		for name, document := range map[string]string{
			"an element":               `["a",` + value + `]`,
			"a field after a long key": `{"` + strings.Repeat("k", 88) + `":` + value + `}`,
		} {
			stream := NewJSONStream(strings.NewReader(document), 101)
			if err := stream.Open(json.Delim(document[0])); err != nil {
				t.Fatal(err)
			}
			read := func() error { var value string; return stream.Decode(&value) }
			var err error
			if document[0] == '[' {
				err = stream.Elements(read)
			} else {
				err = stream.Fields(func(string) error { return read() })
			}
			if want := length == 98; (err == nil) != want || (!want && !errors.Is(err, ErrElementTooLarge)) {
				t.Errorf("%s of %d bytes with its comma or colon at a limit of 101 = %v, want read %v",
					name, length+3, err, want)
			}
		}
	}
}

// Skipping holds one token: a skipped array of a million values allocates little, and one token past the
// stream's value limit is refused.
func TestSkipHoldsOneTokenAtATime(t *testing.T) {
	many := `{"skipped":[` + strings.TrimSuffix(strings.Repeat(`{"k":1},`, 1<<20), ",") + `],"kept":7}`
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	stream := NewJSONStream(strings.NewReader(many), 1<<10)
	kept := 0
	err := stream.Open('{')
	if err == nil {
		err = stream.Fields(func(key string) error {
			if key == "kept" {
				return stream.Decode(&kept)
			}
			return stream.Skip()
		})
	}
	// What the stream still holds is its buffer: buffering the 8 MiB array would have grown it past that.
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(stream)
	if err != nil || kept != 7 {
		t.Fatalf("skipping a million values = %d, %v", kept, err)
	}
	if held := int64(after.HeapAlloc) - int64(before.HeapAlloc); held > 1<<20 {
		t.Fatalf("skipping left %d KiB held", held>>10)
	}
	long := NewJSONStream(strings.NewReader(`{"skipped":"`+strings.Repeat("v", 2000)+`"}`), 1<<10)
	if err := long.Open('{'); err != nil {
		t.Fatal(err)
	}
	if err := long.Fields(func(string) error { return long.Skip() }); !errors.Is(err, ErrElementTooLarge) {
		t.Fatalf("a skipped 2,000-byte token at a value limit of 1 KiB = %v, want the named refusal", err)
	}
}
