// Package kernel holds the dependency-free domain value types (network
// identifiers, token and transaction classifications) shared by pkg/ and
// internal/, so pkg/ never imports internal/. internal/models re-exports them.
package kernel

// TokenType classifies a token by its on-chain standard.
type TokenType string

const (
	TokenTypeTRC20  TokenType = "TRC-20"
	TokenTypeTRC10  TokenType = "TRC-10"
	TokenTypeNative TokenType = "NATIVE"
	TokenTypeERC20  TokenType = "ERC-20"
	TokenTypeBEP20  TokenType = "BEP-20"
)

// BlockchainNetwork is the base string type every per-chain network identifier
// derives from.
type BlockchainNetwork string

// TransactionType classifies a recorded transaction by direction.
type TransactionType string

const (
	TransactionTypeDeposit  TransactionType = "DEPOSIT"
	TransactionTypeWithdraw TransactionType = "WITHDRAW"
	TransactionTypeTransfer TransactionType = "TRANSFER"
)

// Per-chain network identifiers.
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
