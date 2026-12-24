package mainnetcorpus

type evmToken struct {
	Symbol   string
	Contract string
	Decimals uint8
}

// The launch tokens; the BSC ones carry 18 decimals.
var evmTokens = map[string][]evmToken{
	"ethereum": {
		{"USDT", "0xdac17f958d2ee523a2206206994597c13d831ec7", 6},
		{"USDC", "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48", 6},
	},
	"bsc": {
		{"USDT", "0x55d398326f99059ff775485246999027b3197955", 18},
		{"USDC", "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d", 18},
	},
}

var evmChainIDs = map[string]int64{"ethereum": 1, "bsc": 56}

var erc20TransferSelector = []byte{0xa9, 0x05, 0x9c, 0xbb}

func token(chain, symbol string) evmToken {
	for _, candidate := range evmTokens[chain] {
		if candidate.Symbol == symbol {
			return candidate
		}
	}
	panic("no launch token " + chain + " " + symbol)
}

// A transfer the oracle can check against the chain's state: its parties took part in nothing else in the block.
type evmTransfer struct {
	Kind   string `json:"kind"`
	Block  uint64 `json:"block"`
	Tx     string `json:"tx"`
	From   string `json:"from"`
	To     string `json:"to"`
	Token  string `json:"token,omitempty"`
	Amount string `json:"amount"`
	Fee    string `json:"fee"`
}

// A contract's call that sent native value to a plain account, which took part in nothing else in the block.
type evmInternalTransfer struct {
	Block  uint64 `json:"block"`
	Tx     string `json:"tx"`
	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"`
}

type evmHolder struct {
	Holder string `json:"holder"`
	Fresh  string `json:"fresh"`
	// The canonical block the sweep's simulations name.
	Block uint64 `json:"block"`
	Hash  string `json:"hash"`
}
