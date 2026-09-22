package constants

import "github.com/google/uuid"

// Never change: chains.id derives from it in every environment.
var ChainIDNamespace = uuid.MustParse("7a3d2c1b-0e9f-4a8b-9c7d-6e5f4a3b2c1d")

func DeriveChainID(code string) uuid.UUID {
	return uuid.NewSHA1(ChainIDNamespace, []byte(code))
}

// Never change: re-adding a dynamic EVM network must resolve to the same blockchains.id.
var BlockchainIDNamespace = uuid.MustParse("c3e1f0a4-5b62-4d8e-9f10-2a3b4c5d6e7f")

func DeriveBlockchainID(key string) uuid.UUID {
	return uuid.NewSHA1(BlockchainIDNamespace, []byte(key))
}

// Symbol is the native gas symbol; never read it from blockchains.symbol, which holds "BSC", not "BNB".
type ChainInfo struct {
	Code           string
	Name           string
	Symbol         string
	LogoURL        string
	NativeCoinCode string
	BlockchainIDs  []string
}

func (c ChainInfo) ChainID() uuid.UUID { return DeriveChainID(c.Code) }

func (c ChainInfo) NativeCoinID() uuid.UUID { return DeriveCoinID(c.NativeCoinCode) }

var Chains = []ChainInfo{
	{Code: "tron", Name: "Tron", Symbol: "TRX", LogoURL: "/static/trx.svg", NativeCoinCode: "trx",
		BlockchainIDs: []string{TronMainnetBlockchainID, TronNileBlockchainID}},
	{Code: "ethereum", Name: "Ethereum", Symbol: "ETH", LogoURL: "/static/eth.svg", NativeCoinCode: "eth",
		BlockchainIDs: []string{EthereumMainnetBlockchainID, EthereumSepoliaBlockchainID}},
	{Code: "bsc", Name: "Binance Smart Chain", Symbol: "BNB", LogoURL: "/static/bnb.svg", NativeCoinCode: "bnb",
		BlockchainIDs: []string{BSCMainnetBlockchainID, BSCTestnetBlockchainID}},
	{Code: "bitcoin", Name: "Bitcoin", Symbol: "BTC", LogoURL: "/static/btc.svg", NativeCoinCode: "btc",
		BlockchainIDs: []string{BitcoinMainnetBlockchainID, BitcoinSignetBlockchainID}},
	{Code: "solana", Name: "Solana", Symbol: "SOL", LogoURL: "/static/sol.svg", NativeCoinCode: "sol",
		BlockchainIDs: []string{SolanaMainnetBlockchainID, SolanaDevnetBlockchainID}},
	{Code: "xrpl", Name: "XRPL", Symbol: "XRP", LogoURL: "/static/xrp.svg", NativeCoinCode: "xrp",
		BlockchainIDs: []string{XRPLMainnetBlockchainID, XRPLTestnetBlockchainID}},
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
	return DeriveChainID(code), true
}
