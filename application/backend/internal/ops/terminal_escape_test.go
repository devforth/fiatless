package ops

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"strings"
	"testing"
)

// What a CLI command returns is printed by main: an unknown flag's name comes back raw from package flag.
func TestACommandsErrorIsEscapedAndKeepsItsCause(t *testing.T) {
	var out strings.Builder
	err := Run(context.Background(), nil, Dependencies{}, &out, []string{"recovery-begin", "-\x1b]52;c;eA==\a"})
	if err == nil || strings.ContainsAny(err.Error()+out.String(), "\x1b\a") {
		t.Fatalf("returned %q, printed %q", err, out.String())
	}
	// main exits 0 on it.
	if err := Run(context.Background(), nil, Dependencies{}, &out, []string{"recovery-begin", "-h"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("a usage request returned %v", err)
	}
}

// Node and merchant text a CLI command prints cannot drive the operator's terminal, in output or errors.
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
