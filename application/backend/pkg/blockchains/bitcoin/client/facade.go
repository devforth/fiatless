package client

import (
	"fiatless/pkg/blockchains/kernel"
)

type Bitcoin struct {
	Client  *BitcoinClient
	Network kernel.BitcoinNetwork
}

func NewBitcoin(client *BitcoinClient, network kernel.BitcoinNetwork) *Bitcoin {
	return &Bitcoin{Client: client, Network: network}
}
