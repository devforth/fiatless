package wallet

import (
	"crypto/ecdsa"
	"github.com/devforth/fiatless/application/backend/internal/blockchains/bitcoin/address"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/ethereum/go-ethereum/crypto"
)

type BitcoinWallet struct {
	BaseBitcoinWallet
}

func NewBitcoinWallet(privateKey *ecdsa.PrivateKey, network models.BitcoinNetwork, addressType address.BitcoinAddressType) *BitcoinWallet {
	btcecPrivateKey, _ := btcec.PrivKeyFromBytes(crypto.FromECDSA(privateKey))
	return &BitcoinWallet{
		PrivateKey:  btcecPrivateKey,
		AddressType: addressType,
		Network:     network,
	}
}
