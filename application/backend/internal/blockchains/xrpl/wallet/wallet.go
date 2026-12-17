package wallet

import (
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
)

type XRPLWallet struct {
	BaseXRPLWallet
}

func NewXRPLWallet(key *hdkeychain.ExtendedKey) *XRPLWallet {
	return &XRPLWallet{wallet: FromBip32Key(key)}
}
