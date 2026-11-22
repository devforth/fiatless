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

// Round 30 APISEC: node and merchant text a CLI command prints cannot drive the operator's terminal, in output or errors.
func TestSecInputTerminalControlsAreEscapedInEveryForm(t *testing.T) {
	for _, text := range []string{
		"\x1b]8;;https://evil.example\x07click\x1b]8;;\x07", // OSC 8 hyperlink
		"\x1b[2J\x1b[H",          // clear screen
		"\x1b]0;title\x07",       // window title
		"\u009b2J",               // C1 CSI, UTF-8
		"\x9b2J",                 // C1 CSI, raw byte
		"\u202eevil",             // right-to-left override
		"line\rover",             // carriage return overwrite
		"\x1bP+q544e\x1b\\",      // DCS request
		"tab\tand\nnewline stay", // allowed
	} {
		var out bytes.Buffer
		if _, err := (terminalSafeWriter{&out}).Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
		if shown := out.String(); strings.ContainsAny(shown, "\x1b\x07\r\u009b\u202e") || strings.Contains(shown, "\x9b") {
			t.Errorf("%q printed as %q: a control survived", text, shown)
		}
		if message := (terminalSafeError{errors.New(text)}).Error(); strings.ContainsAny(message, "\x1b\x07\r\u009b") {
			t.Errorf("%q as an error prints %q", text, message)
		}
	}
}
