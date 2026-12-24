package mainnetcorpus

import (
	"encoding/hex"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
)

const (
	tronUSDT         = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	tronUSDTDecimals = 6
)

func tronBytes(base58 string) []byte {
	decoded, err := tronaddress.NewTronAddressFromBase58(base58)
	if err != nil {
		panic(err)
	}
	return decoded.Bytes()
}

func tronBase58(raw []byte) string {
	address, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		return "invalid:" + hex.EncodeToString(raw)
	}
	return address.String()
}

type tronTransfer struct {
	Kind   string `json:"kind"`
	Block  uint64 `json:"block"`
	Tx     string `json:"tx"`
	From   string `json:"from"`
	To     string `json:"to"`
	Amount string `json:"amount"`
	Fee    string `json:"fee"`
	// The receipt's result: SUCCESS, or why the contract failed.
	Result string `json:"result"`
}

type tronHolder struct {
	Holder string `json:"holder"`
	Fresh  string `json:"fresh"`
}
