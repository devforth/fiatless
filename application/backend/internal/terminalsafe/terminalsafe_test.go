package terminalsafe

import "testing"

func TestEscapeEscapesWhatWouldDriveATerminal(t *testing.T) {
	for raw, want := range map[string]string{
		"line one\n\tline two é 日本": "line one\n\tline two é 日本",
		"\x1b[2K\r\a\x00\x7f":       `\x1b[2K\r\a\x00\x7f`,
		"\u009b31m":                 `\u009b31m`, // the C1 CSI, as UTF-8
		"\x9b31m":                   `\x9b31m`,   // the C1 CSI, as one raw byte
		"pay \u202eredro":           `pay \u202eredro`,
		"\ufffd stays":              "\ufffd stays",
	} {
		if got := Escape(raw); got != want {
			t.Errorf("Escape(%q) = %q, want %q", raw, got, want)
		}
	}
}
