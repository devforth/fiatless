package applog

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// Round 30 APISEC: every failed public API call logs its decoded path and error, and a node's error text is logged
// too; neither reaches docker logs with a C1 control or a bidirectional override raw.
func TestJSONLogsEscapeC1AndBidiControls(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(handler(&out, slog.LevelInfo))
	logger.Error("public API request failed", "path", "/api/v1/wallets/\u009b2J\u009bH",
		"err", errors.New("node said: \x1b[31mred\x1b[0m ‮desrever"),
		slog.Group("node", "said", "‮pay"))
	line := out.String()
	if strings.ContainsAny(line, "\x1b\u009b‮") {
		t.Errorf("a control reached the log raw: %q", line)
	}
	if !strings.Contains(line, `u009b2J`) || !strings.Contains(line, `u202edesrever`) ||
		!strings.Contains(line, `u202epay`) {
		t.Errorf("the escaped text is missing from the log: %q", line)
	}
}
