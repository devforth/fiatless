package builtins

import (
	"github.com/devforth/fiatless/application/backend/internal/chainids"

	"github.com/google/uuid"
)

// Symbol is the native gas symbol; never read it from blockchains.symbol, which holds "BSC", not "BNB".
type ChainInfo struct {
	Code           string
	Name           string
	Symbol         string
	LogoURL        string
	NativeCoinCode string
	BlockchainIDs  []string
}

func (c ChainInfo) ChainID() uuid.UUID { return chainids.DeriveChainID(c.Code) }

func (c ChainInfo) NativeCoinID() uuid.UUID { return chainids.DeriveCoinID(c.NativeCoinCode) }

var Chains = []ChainInfo{
	{Code: "tron", Name: "TRON", Symbol: "TRX", LogoURL: "/static/trx.svg", NativeCoinCode: "trx",
		BlockchainIDs: []string{chainids.TronMainnetBlockchainID, chainids.TronNileBlockchainID}},
	{Code: "ethereum", Name: "Ethereum", Symbol: "ETH", LogoURL: "/static/eth.svg", NativeCoinCode: "eth",
		BlockchainIDs: []string{chainids.EthereumMainnetBlockchainID, chainids.EthereumSepoliaBlockchainID}},
	{Code: "bsc", Name: "BNB Smart Chain", Symbol: "BNB", LogoURL: "/static/bnb.svg", NativeCoinCode: "bnb",
		BlockchainIDs: []string{chainids.BSCMainnetBlockchainID, chainids.BSCTestnetBlockchainID}},
	{Code: "bitcoin", Name: "Bitcoin", Symbol: "BTC", LogoURL: "/static/btc.svg", NativeCoinCode: "btc",
		BlockchainIDs: []string{chainids.BitcoinMainnetBlockchainID, chainids.BitcoinSignetBlockchainID}},
	{Code: "solana", Name: "Solana", Symbol: "SOL", LogoURL: "/static/sol.svg", NativeCoinCode: "sol",
		BlockchainIDs: []string{chainids.SolanaMainnetBlockchainID, chainids.SolanaDevnetBlockchainID}},
	{Code: "xrpl", Name: "XRPL", Symbol: "XRP", LogoURL: "/static/xrp.svg", NativeCoinCode: "xrp",
		BlockchainIDs: []string{chainids.XRPLMainnetBlockchainID, chainids.XRPLTestnetBlockchainID}},
}

var chainCodeByBlockchainID = func() map[string]string {
	m := make(map[string]string)
	for _, c := range Chains {
		for _, bcID := range c.BlockchainIDs {
			m[bcID] = c.Code
		}
	}
	return m
}()

func ChainIDForBlockchain(blockchainID string) (uuid.UUID, bool) {
	code, ok := chainCodeByBlockchainID[blockchainID]
	if !ok {
		return uuid.Nil, false
	}
	return chainids.DeriveChainID(code), true
}
