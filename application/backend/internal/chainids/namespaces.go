package chainids

import "github.com/google/uuid"

// Never change: chains.id derives from it in every environment.
var ChainIDNamespace = uuid.MustParse("7a3d2c1b-0e9f-4a8b-9c7d-6e5f4a3b2c1d")

func DeriveChainID(code string) uuid.UUID {
	return uuid.NewSHA1(ChainIDNamespace, []byte(code))
}

// Never change: an EVM network taken out of the settings and added again must resolve to the same blockchains.id.
var BlockchainIDNamespace = uuid.MustParse("c3e1f0a4-5b62-4d8e-9f10-2a3b4c5d6e7f")

func DeriveBlockchainID(key string) uuid.UUID {
	return uuid.NewSHA1(BlockchainIDNamespace, []byte(key))
}

// Never change: coins.id derives from it in every environment.
var CoinIDNamespace = uuid.MustParse("9b1c0de5-3f7a-4e2b-8c6d-1a2b3c4d5e6f")

// From Code, never the symbol: symbols change and collide.
func DeriveCoinID(code string) uuid.UUID {
	return uuid.NewSHA1(CoinIDNamespace, []byte(code))
}
