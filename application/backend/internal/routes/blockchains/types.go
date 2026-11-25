package blockchains

import "fiatless/pkg/blockchains/evm/chainsource"

type GetAvailableEVMChainsResponse struct {
	Chains []chainsource.EVMChain `json:"chains"`
}

type CreateEVMChainRequestBody struct {
	Name           string  `json:"name"`
	Symbol         string  `json:"symbol"`
	ChainID        int64   `json:"chain_id"`
	ExplorerURL    string  `json:"explorer_url"`
	NativeName     string  `json:"native_name"`
	NativeSymbol   string  `json:"native_symbol"`
	NativeDecimals *int    `json:"native_decimals"`
	Slip44         *uint32 `json:"slip44"`

	SignerProfile  string `json:"signer_profile"`
	NodeProfile    string `json:"node_profile"`
	IndexerProfile string `json:"indexer_profile"`

	// Its fee policy's first revision, with the default estimation: no default fits every chain's wei.
	MaximumGasLimit        uint64 `json:"maximum_gas_limit"`
	MaximumFeePerGasAtomic string `json:"maximum_fee_per_gas_atomic"`
	MaximumTotalFeeAtomic  string `json:"maximum_total_fee_atomic"`
}

type CreateEVMChainResponse struct {
	ID           string `json:"id"`
	Status       string `json:"status"`
	ConfigDigest string `json:"config_digest"`
}
