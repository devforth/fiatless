package utils

import (
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	bip39 "github.com/tyler-smith/go-bip39"
)

// Every spelling but single spaces derives keys no standard wallet restores from the phrase, or none at all.
func TestOnlySingleSpacesSpellAPhraseAsStandardWalletsReadIt(t *testing.T) {
	const phrase = "legal winner thank year wave sausage worth useful legal winner thank yellow"
	words := strings.Fields(phrase)
	if err := CheckMnemonic(phrase); err != nil {
		t.Fatalf("the standard spelling was refused: %v", err)
	}
	for name, spelling := range map[string]string{
		"one word per line":          strings.Join(words, "\n"),
		"one word per line, newline": strings.Join(words, "\n") + "\n",
		"tabs":                       strings.Join(words, "\t"),
		"CRLF lines":                 strings.Join(words, "\r\n"),
		"no-break spaces":            strings.Join(words, "\u00a0"),
		"one no-break space":         strings.Replace(phrase, " ", "\u00a0", 1),
		"trailing newline":           phrase + "\n",
		"surrounding spaces":         " " + phrase + " ",
		"double space":               strings.Replace(phrase, " ", "  ", 1),
		"two lines of six":           strings.Join(words[:6], " ") + "\n" + strings.Join(words[6:], " "),
	} {
		if err := CheckMnemonic(spelling); !errors.Is(err, ErrMnemonicSpacing) {
			t.Errorf("%s: CheckMnemonic = %v, want %v", name, err, ErrMnemonicSpacing)
		}
		_, deriveErr := NewKeyFromMnemonic(spelling, "", 0x8000002C, 60, 0, 0, 0)
		if DerivableMnemonic(spelling) != (deriveErr == nil) {
			t.Errorf("%s: DerivableMnemonic = %v, but derivation says %v", name, DerivableMnemonic(spelling), deriveErr)
		}
	}
	for name, invalid := range map[string]string{
		"capitals":       strings.ToUpper(phrase),
		"wrong checksum": strings.Replace(phrase, "yellow", "year", 1),
		"eleven words":   strings.Join(words[:11], " "),
		"a typo":         strings.Replace(phrase, "yellow", "yelow", 1),
	} {
		if err := CheckMnemonic(invalid); !errors.Is(err, ErrNotBIP39) {
			t.Errorf("%s: CheckMnemonic = %v, want %v", name, err, ErrNotBIP39)
		}
	}
}

// BIP39 wallets hash the passphrase's NFKD form, so a composed character derives other keys here.
func TestOnlyAnNFKDPassphraseDerivesWhatStandardWalletsRestore(t *testing.T) {
	for passphrase, want := range map[string]error{
		"":                     nil,
		"plain ascii":          nil,
		"cafe\u0301":           nil,
		"caf\u00e9":            ErrPassphraseNotNFKD,
		"\u2160 roman numeral": ErrPassphraseNotNFKD,
	} {
		if err := CheckPassphrase(passphrase); !errors.Is(err, want) {
			t.Errorf("CheckPassphrase(%q) = %v, want %v", passphrase, err, want)
		}
	}
}

// A paper backup shows none of these, and no hardware-wallet keyboard types them.
func TestAPassphraseAPaperBackupCannotShowIsRefused(t *testing.T) {
	for passphrase, want := range map[string]error{
		"correct horse battery staple": nil,
		"secret\n":                     ErrPassphraseNotPrintable,
		"secret\r":                     ErrPassphraseNotPrintable,
		"sec\tret":                     ErrPassphraseNotPrintable,
		"sec\x00ret":                   ErrPassphraseNotPrintable,
		"sec\u200bret":                 ErrPassphraseNotPrintable,
		"sec\u00adret":                 ErrPassphraseNotPrintable,
		"\u202esecret":                 ErrPassphraseNotPrintable,
		" secret":                      ErrPassphraseNotPrintable,
		"secret ":                      ErrPassphraseNotPrintable,
		"secret\u2028":                 ErrPassphraseNotPrintable,
		"sec\u2028ret":                 ErrPassphraseNotPrintable,
		"sec\u2029ret":                 ErrPassphraseNotPrintable,
		"sec\u1680ret":                 ErrPassphraseNotPrintable,
		"sec\ue000ret":                 ErrPassphraseNotPrintable,
		// Printable to unicode.IsPrint, blank on paper: default-ignorable, variation selectors, the blank braille cell.
		"sec\u034fret":     ErrPassphraseNotPrintable,
		"sec\u115fret":     ErrPassphraseNotPrintable,
		"sec\u1160ret":     ErrPassphraseNotPrintable,
		"sec\u17b4ret":     ErrPassphraseNotPrintable,
		"secret\ufe0f":     ErrPassphraseNotPrintable,
		"sec\u180bret":     ErrPassphraseNotPrintable,
		"sec\U000e0100ret": ErrPassphraseNotPrintable,
		"sec\u2800ret":     ErrPassphraseNotPrintable,
		"cafe\u0301 \u043f\u0430\u0440\u043e\u043b\u044c": nil,
	} {
		if err := CheckPassphrase(passphrase); !errors.Is(err, want) {
			t.Errorf("CheckPassphrase(%q) = %v, want %v", passphrase, err, want)
		}
	}
	if got := ErrPassphraseNotPrintable.Error(); got != "must be printable characters with nothing around them" {
		t.Errorf("the refusal reads %q", got)
	}
}

func TestEveryPublicPhraseIsAPhraseAndIsKnownInAnySpelling(t *testing.T) {
	for _, phrase := range publicMnemonics {
		if err := CheckMnemonic(phrase); err != nil {
			t.Errorf("listed public phrase %q never matches a usable seed: %v", phrase, err)
		}
		if !PublicMnemonic(strings.ReplaceAll(phrase, " ", "\t")) {
			t.Errorf("%q spelled with tabs is not known as public", phrase)
		}
	}
	private, err := bip39.NewMnemonic([]byte("fiatless private"))
	if err != nil {
		t.Fatal(err)
	}
	if PublicMnemonic(private) {
		t.Fatalf("a phrase from fresh entropy is reported public")
	}
}

// The release contract refuses the same phrases in the production artifacts.
func TestTheReleaseContractListsTheSamePublicPhrasesInOrder(t *testing.T) {
	script, err := os.ReadFile("../../../../scripts/release/verify-production-contract.sh")
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?s)\nPUBLIC_PHRASES=\(\n(.*?)\n\)\n`).FindSubmatch(script)
	if block == nil {
		t.Fatal("the release contract has no PUBLIC_PHRASES list")
	}
	var listed []string
	for _, phrase := range regexp.MustCompile(`(?m)^\s*'([^']*)'$`).FindAllSubmatch(block[1], -1) {
		listed = append(listed, string(phrase[1]))
	}
	if !slices.Equal(listed, publicMnemonics) {
		t.Fatalf("PUBLIC_PHRASES in the release contract:\n%q\npublicMnemonics:\n%q", listed, publicMnemonics)
	}
}
