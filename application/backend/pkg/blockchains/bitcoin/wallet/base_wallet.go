package wallet

import (
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/bitcoin/address"
	"github.com/devforth/fiatless/application/backend/pkg/blockchains/kernel"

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

func (w *BaseBitcoinWallet) GetPrivateKey() *btcec.PrivateKey {
	return w.PrivateKey
}

func (w *BaseBitcoinWallet) GetAddressType() address.BitcoinAddressType {
	return w.AddressType
}

func (w *BaseBitcoinWallet) GetNetwork() kernel.BitcoinNetwork {
	return w.Network
}
