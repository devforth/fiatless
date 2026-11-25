package chains

import (
	"regexp"
	"strings"
	"testing"

	"fiatless/internal/config"
)

// Mainnet refuses a public seed or one a standard wallet would not restore; testnet only what derivation refuses.
func TestASeedIsRefusedByNameOnlyWhereItMustBe(t *testing.T) {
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
		mode                 config.Mode
		mnemonic, passphrase string
		slip10               bool
		want                 string
	}{
		{"a private phrase", config.ModeMainnet, mainnetTestMnemonic, "", false, ""},
		{"a public phrase, whatever the passphrase", config.ModeMainnet, public, "private-passphrase", false, published},
		{"a public phrase on tabs", config.ModeMainnet, strings.ReplaceAll(public, " ", "\t"), "", false, published},
		{"tabs", config.ModeMainnet, tabs, "", false, spacing},
		{"tabs on SLIP-10", config.ModeMainnet, tabs, "", true, spacing},
		{"a typo", config.ModeMainnet, typo, "", false, notBIP39},
		{"a composed passphrase", config.ModeMainnet, mainnetTestMnemonic, "caf\u00e9", false, nfkd},
		{"testnet keeps a public phrase", config.ModeTestnet, public, "", false, ""},
		{"testnet derives tabs as before", config.ModeTestnet, tabs, "", false, ""},
		{"testnet names a spacing BIP-32 never derived", config.ModeTestnet, doubleSpace, "", false, spacing},
		{"testnet derives that spacing on SLIP-10 as before", config.ModeTestnet, doubleSpace, "", true, ""},
		{"testnet names a typo", config.ModeTestnet, typo, "", false, notBIP39},
		{"testnet derives a composed passphrase as before", config.ModeTestnet, mainnetTestMnemonic, "caf\u00e9", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := seedSetting{
				setting: "TRON_WALLET_MNEMONIC", passphraseSetting: "TRON_WALLET_PASSPHRASE",
				mnemonic: tc.mnemonic, passphrase: tc.passphrase, slip10: tc.slip10,
			}.refusal(tc.mode)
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
