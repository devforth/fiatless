package chains

import (
	"regexp"
	"strings"
	"testing"
)

// Every network refuses a public seed, and one a standard wallet would not restore, by its setting's name.
func TestASeedIsRefusedByNameOnEveryNetwork(t *testing.T) {
	t.Parallel()
	const public = "test test test test test test test test test test test junk"
	words := strings.Fields(mainnetTestMnemonic)
	tabs := strings.Join(words, "\t")
	doubleSpace := strings.Replace(mainnetTestMnemonic, " ", "  ", 1)
	typo := strings.Join(words[:11], " ") + " " + words[11][:len(words[11])-1]
	const (
		spacing   = "TRON_WALLET_MNEMONIC must be its words separated by single spaces; check the value in your secret manager"
		notBIP39  = "TRON_WALLET_MNEMONIC is not a BIP39 seed phrase: "
		published = "TRON_WALLET_MNEMONIC is a public test phrase; generate a fresh seed offline"
		nfkd      = "TRON_WALLET_PASSPHRASE must be in Unicode NFKD form"
	)
	for _, tc := range []struct {
		name                 string
		mnemonic, passphrase string
		want                 string
	}{
		{"a private phrase", mainnetTestMnemonic, "", ""},
		{"a public phrase, whatever the passphrase", public, "private-passphrase", published},
		{"a public phrase on tabs", strings.ReplaceAll(public, " ", "\t"), "", published},
		{"tabs", tabs, "", spacing},
		{"a double space", doubleSpace, "", spacing},
		{"a typo", typo, "", notBIP39},
		{"a composed passphrase", mainnetTestMnemonic, "caf\u00e9", nfkd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := seedSetting{
				setting: "TRON_WALLET_MNEMONIC", passphraseSetting: "TRON_WALLET_PASSPHRASE",
				mnemonic: tc.mnemonic, passphrase: tc.passphrase,
			}.refusal()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("refusal = %v, want %q", err, tc.want)
			}
			for _, secret := range append(strings.Fields(mainnetTestMnemonic), "caf\u00e9", "private-passphrase") {
				if regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(secret) + `\b`).MatchString(err.Error()) {
					t.Fatalf("the refusal says %q, from the seed or its passphrase: %v", secret, err)
				}
			}
		})
	}
}
