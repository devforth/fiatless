package wallet

import (
	"crypto/ecdsa"
	"fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/kernel"

	"github.com/btcsuite/btcd/btcec/v2"
)

type BaseBitcoinWallet struct {
	PrivateKey  *btcec.PrivateKey
	AddressType address.BitcoinAddressType
	Network     kernel.BitcoinNetwork
}

func (w *BaseBitcoinWallet) GetAddress() *address.BitcoinAddress {
	addr, err := address.NewBitcoinAddressFromPrivateKey(w.PrivateKey, w.AddressType, w.Network)
	if err != nil {
		return nil
	}
	return addr
}

func NewBaseBitcoinWallet(privateKey *ecdsa.PrivateKey, addressType address.BitcoinAddressType, network kernel.BitcoinNetwork) *BaseBitcoinWallet {
	//nolint:staticcheck // stdlib PrivateKey.Bytes rejects secp256k1; btcec needs raw scalar bytes.
	btcecPrivateKey, _ := btcec.PrivKeyFromBytes(privateKey.D.Bytes())
	return &BaseBitcoinWallet{
		PrivateKey:  btcecPrivateKey,
		AddressType: addressType,
		Network:     network,
	}
}

func (w *BaseBitcoinWallet) GetPrivateKey() *btcec.PrivateKey {
	return w.PrivateKey
}

func (w *BaseBitcoinWallet) GetAddressType() address.BitcoinAddressType {
	return w.AddressType
}

func (w *BaseBitcoinWallet) GetNetwork() kernel.BitcoinNetwork {
	return w.Network
}
