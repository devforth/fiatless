package applog

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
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
	head := strings.Repeat("9", maxValueBytes-1)
	long := head + "é" + strings.Repeat("9", 32<<20)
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
