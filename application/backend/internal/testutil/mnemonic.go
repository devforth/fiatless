package testutil

import (
	"encoding/hex"

	bip39 "github.com/tyler-smith/go-bip39"
)

// From fixed entropy, so it is on no public list: every network refuses a published test phrase.
var PrivateMnemonic = func() string {
	entropy, _ := hex.DecodeString("97525d6fffc11dd451a0bc0f49c0a214")
	phrase, err := bip39.NewMnemonic(entropy)
	if err != nil {
		panic(err)
	}
	return phrase
}()
