package constants

import "github.com/google/uuid"

// ChainIDNamespace seeds deterministic chain UUIDs from a chain's stable Code,
// so the same code always maps to the same chains.id across environments.
var ChainIDNamespace = uuid.MustParse("7a3d2c1b-0e9f-4a8b-9c7d-6e5f4a3b2c1d")

// DeriveChainID returns the stable UUID for a logical chain from its code.
func DeriveChainID(code string) uuid.UUID {
	return uuid.NewSHA1(ChainIDNamespace, []byte(code))
}

// BlockchainIDNamespace seeds deterministic blockchain (concrete network) UUIDs.
// A dynamically added EVM network derives its blockchains.id from its chain code,
// so re-adding the same network resolves to the same row instead of duplicating it.
var BlockchainIDNamespace = uuid.MustParse("c3e1f0a4-5b62-4d8e-9f10-2a3b4c5d6e7f")

// DeriveBlockchainID returns the stable UUID for a concrete network from a key
// (for dynamic EVM chains, the chain code "evm-<chainId>").
func DeriveBlockchainID(key string) uuid.UUID {
	return uuid.NewSHA1(BlockchainIDNamespace, []byte(key))
}

// ChainInfo is a logical blockchain family (Tron, Ethereum, …). The concrete
// networks are the blockchain rows seeded in db_init; BlockchainIDs lists the
// network IDs that belong to this chain so the seed can set their chain_id.
//
// Symbol is the native gas symbol and is also carried as a denormalized display
// field; it is sourced here (from the native coin), never from blockchains.symbol
// (which holds "BSC", not the native "BNB").
type ChainInfo struct {
	Code           string
	Name           string
	Symbol         string
	LogoURL        string
	NativeCoinCode string // Code of the native Coin in the Coins registry
	BlockchainIDs  []string
}

// ChainID is the deterministic UUID of this chain's row.
func (c ChainInfo) ChainID() uuid.UUID { return DeriveChainID(c.Code) }

// NativeCoinID is the deterministic UUID of this chain's native coin.
func (c ChainInfo) NativeCoinID() uuid.UUID { return DeriveCoinID(c.NativeCoinCode) }

// Chains is the source of truth for logical blockchain identities. Each entry
// groups the concrete network rows (see db_init initBlockchains) under one
// logical parent.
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

// chainCodeByBlockchainID maps each concrete network ID to its chain code,
// built once from Chains.
var chainCodeByBlockchainID = func() map[string]string {
	m := make(map[string]string)
	for _, c := range Chains {
		for _, bcID := range c.BlockchainIDs {
			m[bcID] = c.Code
		}
	}
	return m
}()

// ChainIDForBlockchain returns the logical chain UUID a concrete network belongs
// to. ok is false if the blockchain ID is not part of any known chain.
func ChainIDForBlockchain(blockchainID string) (uuid.UUID, bool) {
	code, ok := chainCodeByBlockchainID[blockchainID]
	if !ok {
		return uuid.Nil, false
	}
	return DeriveChainID(code), true
}
