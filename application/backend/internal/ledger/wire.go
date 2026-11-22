package ledger

import (
	"math"
	"math/big"
)

// The most atomic units one transfer of the asset carries, as its family's signer checks it: Solana's u64 lamports and
// token amounts; a signed 64-bit field for Bitcoin satoshis, XRPL drops and Tron's native amount; otherwise a 256-bit
// word (an EVM transfer, a TRC-20 call). Each signer package pins its own check to this.
func MaxTransferAtomic(chainCode, standard string) *big.Int {
	switch {
	case chainCode == "solana":
		return new(big.Int).SetUint64(math.MaxUint64)
	case chainCode == "bitcoin" || chainCode == "xrpl" || chainCode == "tron" && standard == "native":
		return big.NewInt(math.MaxInt64)
	}
	return new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
}
