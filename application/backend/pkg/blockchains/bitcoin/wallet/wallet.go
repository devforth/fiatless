package wallet

import (
	"crypto/ecdsa"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/bitcoin/address"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/kernel"

	"github.com/btcsuite/btcd/btcec/v2"
)

type BitcoinWallet struct {
	BaseBitcoinWallet
}

func NewBitcoinWallet(privateKey *ecdsa.PrivateKey, network kernel.BitcoinNetwork, addressType address.BitcoinAddressType) *BitcoinWallet {
	//nolint:staticcheck // stdlib PrivateKey.Bytes rejects secp256k1; btcec needs raw scalar bytes.
	btcecPrivateKey, _ := btcec.PrivKeyFromBytes(privateKey.D.Bytes())
	return &BitcoinWallet{
		BaseBitcoinWallet: BaseBitcoinWallet{
			PrivateKey:  btcecPrivateKey,
			AddressType: addressType,
			Network:     network,
		},
	}
}
