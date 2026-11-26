// Package kernel holds dependency-free domain types so pkg/ never imports internal/; internal/models re-exports them.
package kernel

type BlockchainNetwork string

type (
	EthereumNetwork BlockchainNetwork
	TronNetwork     BlockchainNetwork
	BSCNetwork      BlockchainNetwork
	BitcoinNetwork  BlockchainNetwork
	SolanaNetwork   BlockchainNetwork
	XRPLNetwork     BlockchainNetwork
)

const (
	TronTestnetNile        TronNetwork     = "NILE"
	EthereumTestnetSepolia EthereumNetwork = "SEPOLIA"
	BSCTestnet             BSCNetwork      = "TESTNET"
	TronMainnet            TronNetwork     = "MAINNET"
	EthereumMainnet        EthereumNetwork = "MAINNET"
	BSCMainnet             BSCNetwork      = "MAINNET"
	BitcoinSignet          BitcoinNetwork  = "SIGNET"
	BitcoinMainnet         BitcoinNetwork  = "MAINNET"
	SolanaDevnet           SolanaNetwork   = "DEVNET"
	SolanaMainnet          SolanaNetwork   = "MAINNET"
	XRPLTestnet            XRPLNetwork     = "TESTNET"
	XRPLMainnet            XRPLNetwork     = "MAINNET"
)
