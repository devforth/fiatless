package applog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"
)

// Every failed public API call logs its decoded path and error, and a node's error text is logged
// too; neither reaches docker logs with a C1 control or a bidirectional override raw.
func TestJSONLogsEscapeC1AndBidiControls(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(handler(&out, slog.LevelInfo))
	logger.Error("public API request failed", "path", "/api/v1/wallets/\u009b2J\u009bH",
		"err", errors.New("node said: \x1b[31mred\x1b[0m \u202edesrever"),
		slog.Group("node", "said", "\u202epay"))
	line := out.String()
	if strings.ContainsAny(line, "\x1b\u009b\u202e") {
		t.Errorf("a control reached the log raw: %q", line)
	}
	if !strings.Contains(line, `u009b2J`) || !strings.Contains(line, `u202edesrever`) ||
		!strings.Contains(line, `u202epay`) {
		t.Errorf("the escaped text is missing from the log: %q", line)
	}
}

// A node's oversized JSON number reaches its decode error whole; the log line takes a few KiB of each value, cut at a
// rune start.
func TestJSONLogsCutEachLongValueAtARuneStart(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(handler(&out, slog.LevelInfo))
	// A rune two bytes before the cap: cut inside it, part of its escaped bytes would still fit the line.
	head := strings.Repeat("9", maxValueBytes-2)
	long := head + "€" + strings.Repeat("9", 32<<20)
	logger.Error("task failed", "path", long, "err", errors.New(long), "whole", strings.Repeat("7", maxValueBytes))
	if out.Len() > 4*maxValueBytes {
		t.Fatalf("a log line of %d bytes", out.Len())
	}
	var line map[string]any
	if err := json.Unmarshal(out.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"path", "err"} {
		if value, _ := line[key].(string); value != head+"… (truncated)" {
			t.Errorf("%s was logged as %d bytes ending %q, want the text before the cut rune and the marker", key,
				len(value), value[max(len(value)-24, 0):])
		}
	}
	if line["whole"] != strings.Repeat("7", maxValueBytes) {
		t.Errorf("a value at the cap was cut")
	}
}

// A hostile node's error may be made of what escaping and JSON quoting multiply: the cap counts the bytes the line
// takes.
func TestJSONLogsCutEachValueByTheBytesItWrites(t *testing.T) {
	for name, unit := range map[string]string{
		"C0 controls": "\x01", "bytes that are not UTF-8": "\xff", "bidi overrides": "\u202e", "newlines": "\n",
		"quotes and backslashes": `"\`, "line separators": "\u2028",
	} {
		var out bytes.Buffer
		slog.New(handler(&out, slog.LevelInfo)).Error("task failed",
			"err", errors.New(strings.Repeat(unit, (32<<20)/len(unit))))
		if out.Len() > maxValueBytes+256 || !strings.Contains(out.String(), "(truncated)") {
			t.Errorf("%s: a line of %d bytes", name, out.Len())
		}
	}
}

// Init on a file standing in for stdout; the previous loggers come back when the test ends.
func initOnto(t *testing.T) *os.File {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	stdout, logger, fallback := os.Stdout, current.Load(), slog.Default()
	t.Cleanup(func() {
		os.Stdout = stdout
		current.Store(logger)
		slog.SetDefault(fallback)
		_ = file.Close()
	})
	os.Stdout = file
	Init(slog.LevelInfo)
	return file
}

// Two values at their cap, a recovered panic's value of another kind and a long key each pass Docker's 16 KiB line: the
// line is replaced by a valid one that names the cut and keeps the original's msg in its head. Quotes first, so the
// head is mostly what quoting it again doubles.
func TestNoLogLinePassesSixteenKiB(t *testing.T) {
	stdout := initOnto(t)
	L().Error("database statement failed", "err", errors.New(strings.Repeat(`"`, maxValueBytes)),
		"sql", strings.Repeat("s", maxValueBytes))
	L().Error("task panicked", slog.Any("panic", make([]byte, 1<<20)))
	L().Error("task failed", strings.Repeat("k", 32<<10), "value")
	written, err := os.ReadFile(stdout.Name())
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(written), "\n")
	if len(lines) != 4 || lines[3] != "" {
		t.Fatalf("%d lines, want 3: %.300q", len(lines)-1, written)
	}
	for index, msg := range []string{"database statement failed", "task panicked", "task failed"} {
		line := lines[index]
		if len(line) > maxLineBytes || !json.Valid([]byte(line)) || !strings.Contains(line, `"msg":"log line cut"`) ||
			!strings.Contains(line, msg) {
			t.Errorf("%s: a line of %d bytes: %.300q", msg, len(line), line)
		}
	}
}

// A line within the cap is written as the handler wrote it, byte for byte.
func TestAShortLogLineIsWrittenUnchanged(t *testing.T) {
	record := slog.NewRecord(time.Date(2026, 12, 17, 6, 0, 0, 0, time.UTC), slog.LevelInfo, "deposit address issued", 0)
	record.AddAttrs(slog.String("blockchain_id", "b2a6f906-1619-47b5-9c02-97f03e35a0c3"))
	var plain, capped bytes.Buffer
	if err := handler(&plain, slog.LevelInfo).Handle(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	if err := handler(lineCap{&capped}, slog.LevelInfo).Handle(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	if plain.Len() == 0 || !bytes.Equal(plain.Bytes(), capped.Bytes()) {
		t.Fatalf("the capped line %q differs from the handler's %q", capped.String(), plain.String())
	}
}

// The cap counts the newline: a line of exactly 16 KiB passes whole, one byte more is replaced, and Write answers the
// line's length either way, as io.Writer asks.
func TestTheLogLineCapCountsTheNewline(t *testing.T) {
	line := func(size int) []byte {
		return []byte(`{"msg":"` + strings.Repeat("a", size-len("{\"msg\":\"\"}\n")) + "\"}\n")
	}
	for size, replaced := range map[int]bool{maxLineBytes: false, maxLineBytes + 1: true} {
		var out bytes.Buffer
		written, err := lineCap{&out}.Write(line(size))
		switch {
		case err != nil || written != size:
			t.Errorf("a line of %d bytes: Write answered %d, %v", size, written, err)
		case !replaced && !bytes.Equal(out.Bytes(), line(size)):
			t.Errorf("a line of %d bytes was changed to %d bytes", size, out.Len())
		case replaced && (out.Len() > maxLineBytes || !json.Valid(out.Bytes()) ||
			!strings.Contains(out.String(), `"msg":"log line cut"`) ||
			!strings.Contains(out.String(), fmt.Sprintf(`"bytes":%d`, size))):
			t.Errorf("a line of %d bytes became %d bytes: %.200q", size, out.Len(), out.String())
		}
	}
}
