package wallet

import (
	"crypto/ecdsa"
	"fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/bitcoin/client"
	"fiatless/pkg/blockchains/kernel"

	"github.com/btcsuite/btcd/btcec/v2"
)

type BitcoinWallet struct {
	BaseBitcoinWallet
	client *client.Bitcoin
}

func NewBitcoinWallet(privateKey *ecdsa.PrivateKey, client *client.Bitcoin, network kernel.BitcoinNetwork, addressType address.BitcoinAddressType) *BitcoinWallet {
	//nolint:staticcheck // stdlib PrivateKey.Bytes rejects secp256k1; btcec needs raw scalar bytes.
	btcecPrivateKey, _ := btcec.PrivKeyFromBytes(privateKey.D.Bytes())
	return &BitcoinWallet{
		BaseBitcoinWallet: BaseBitcoinWallet{
			PrivateKey:  btcecPrivateKey,
			AddressType: addressType,
			Network:     network,
		},
		client: client,
	}
}
