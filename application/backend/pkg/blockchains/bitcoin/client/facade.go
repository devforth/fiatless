package client

import (
	"fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/kernel"

	"github.com/shopspring/decimal"
)

type Bitcoin struct {
	Client  *BitcoinClient
	Network kernel.BitcoinNetwork
}

func NewBitcoin(client *BitcoinClient, network kernel.BitcoinNetwork) *Bitcoin {
	return &Bitcoin{Client: client, Network: network}
}

func (b *Bitcoin) GetBalance(address address.BitcoinAddress) (decimal.Decimal, error) {
	return b.Client.GetBalance(address.String())
}
