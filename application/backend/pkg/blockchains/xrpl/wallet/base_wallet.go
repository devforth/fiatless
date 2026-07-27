package wallet

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/Peersyst/xrpl-go/keypairs"
	xrpl_types "github.com/Peersyst/xrpl-go/xrpl/transaction/types"
	xrpl_wallet "github.com/Peersyst/xrpl-go/xrpl/wallet"
	"github.com/tyler-smith/go-bip32"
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

// SDKWallet exposes the signing wallet so a caller that needs more than
// SignTransaction returns — the canonical outbound lane needs the transaction
// hash the SDK computes alongside the blob, which this wrapper discards — can
// use the SAME derived key rather than re-deriving it from the path and risking
// the two drifting apart.
func (w *BaseXRPLWallet) SDKWallet() *xrpl_wallet.Wallet {
	if w == nil {
		return nil
	}
	return w.wallet
}

func FromBip32Key(bip32Key *bip32.Key) *xrpl_wallet.Wallet {
	privKey := strings.ToUpper(hex.EncodeToString(bip32Key.Key))
	pubKey := strings.ToUpper(hex.EncodeToString(bip32Key.PublicKey().Key))
	classicAddr, _ := keypairs.DeriveClassicAddress(pubKey)
	return &xrpl_wallet.Wallet{
		PrivateKey:     fmt.Sprintf("00%s", privKey),
		PublicKey:      pubKey,
		Seed:           "",
		ClassicAddress: xrpl_types.Address(classicAddr),
	}
}

func NewBaseXRPLWallet(bip32Key *bip32.Key) *BaseXRPLWallet {
	return &BaseXRPLWallet{
		wallet: FromBip32Key(bip32Key),
	}
}
