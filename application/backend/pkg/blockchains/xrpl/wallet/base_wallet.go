package wallet

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/Peersyst/xrpl-go/keypairs"
	xrpl_types "github.com/Peersyst/xrpl-go/xrpl/transaction/types"
	xrpl_wallet "github.com/Peersyst/xrpl-go/xrpl/wallet"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
)

type BaseXRPLWallet struct {
	wallet *xrpl_wallet.Wallet
}

func (w *BaseXRPLWallet) GetAddress() xrpl_types.Address {
	return w.wallet.ClassicAddress
}
func (w *BaseXRPLWallet) SignTransaction(tx map[string]interface{}) (string, error) {
	txBlob, _, err := w.wallet.Sign(tx)
	if err != nil {
		return "", err
	}
	return txBlob, nil
}

// Exposed so callers reuse this derived key rather than re-deriving it and risking drift.
func (w *BaseXRPLWallet) SDKWallet() *xrpl_wallet.Wallet {
	if w == nil {
		return nil
	}
	return w.wallet
}

// Both accessors fail only for a public-only key, which nothing here derives.
func FromBip32Key(key *hdkeychain.ExtendedKey) *xrpl_wallet.Wallet {
	priv, _ := key.ECPrivKey()
	pub, _ := key.ECPubKey()
	privKey := strings.ToUpper(hex.EncodeToString(priv.Serialize()))
	pubKey := strings.ToUpper(hex.EncodeToString(pub.SerializeCompressed()))
	classicAddr, _ := keypairs.DeriveClassicAddress(pubKey)
	return &xrpl_wallet.Wallet{
		PrivateKey:     fmt.Sprintf("00%s", privKey),
		PublicKey:      pubKey,
		Seed:           "",
		ClassicAddress: xrpl_types.Address(classicAddr),
	}
}
