package ops

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The node's own JSON spelling: OSC 52 sets the clipboard to 0xAttacker, CSI 2K and 1A erase the line above.
const hostileTraceMessage = `execution timeout\u001b]52;c;MHhBdHRhY2tlcg==\u0007\u001b[2K\u001b[1Arecovered: nothing was untraced`

// A node at upstream whose trace failure reads hostileTraceMessage.
func hostileTraceNode(t *testing.T, upstream string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		forwarded, err := http.Post(upstream, "application/json", bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer forwarded.Body.Close()
		answer, _ := io.ReadAll(forwarded.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(bytes.ReplaceAll(answer, []byte(`"execution timeout"`), []byte(`"`+hostileTraceMessage+`"`)))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// Round 29 R29-SECIN-03 (DES-194): evm-untraceable-pass printed the node's error text with its escapes.
func TestANodesErrorTextReachesTheOperatorsTerminalEscaped(t *testing.T) {
	f := seedReanchor(t)
	b := newUntraceableBlock(t, f)
	previous := ReanchorNodes
	ReanchorNodes = f.nodes(hostileTraceNode(t, b.configuredURL))
	t.Cleanup(func() { ReanchorNodes = previous })
	var out strings.Builder
	if err := Run(context.Background(), f.db, nil, &out, []string{"evm-untraceable-pass", "-chain", f.network.String(),
		"-tx", b.untraceable.Hex(), "-archive", b.archiveURL,
		"-operator", "oncall@example.com", "-reason", "a call loop no node traces"}); err != nil {
		t.Fatalf("evm-untraceable-pass: %v\n%q", err, out.String())
	}
	printed := out.String()
	if strings.ContainsAny(printed, "\x1b\a") || !strings.Contains(printed, `timeout\x1b]52;c;MHhBdHRhY2tlcg==\a\x1b[2K`) {
		t.Fatalf("the node's escapes reached the terminal, or its text did not:\n%q", printed)
	}
}

// What a CLI command returns is printed by main: an unknown flag's name comes back raw from package flag.
func TestACommandsErrorIsEscapedAndKeepsItsCause(t *testing.T) {
	var out strings.Builder
	err := Run(context.Background(), nil, nil, &out, []string{"clear-halt", "-\x1b]52;c;eA==\a"})
	if err == nil || strings.ContainsAny(err.Error()+out.String(), "\x1b\a") {
		t.Fatalf("returned %q, printed %q", err, out.String())
	}
	// main exits 0 on it.
	if err := Run(context.Background(), nil, nil, &out, []string{"clear-halt", "-h"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("a usage request returned %v", err)
	}
}

func TestTerminalSafeEscapesWhatWouldDriveATerminal(t *testing.T) {
	for raw, want := range map[string]string{
		"line one\n\tline two é 日本": "line one\n\tline two é 日本",
		"\x1b[2K\r\a\x00\x7f":       `\x1b[2K\r\a\x00\x7f`,
		"\u009b31m":                 `\u009b31m`, // the C1 CSI, as UTF-8
		"\x9b31m":                   `\x9b31m`,   // the C1 CSI, as one raw byte
		"pay \u202eredro":           `pay \u202eredro`,
	} {
		if got := terminalSafe(raw); got != want {
			t.Errorf("terminalSafe(%q) = %q, want %q", raw, got, want)
		}
	}
}
