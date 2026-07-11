package constants

import "fiatless/internal/models"

func GetBitcoinTokenID(network models.BitcoinNetwork) string {
	return DeriveTokenID(GetBitcoinBlockchainID(network), "").String()
}

func GetTRXTokenID(network models.TronNetwork) string {
	return DeriveTokenID(GetTronBlockchainID(network), "").String()
}

func GetSolanaTokenID(network models.SolanaNetwork) string {
	return DeriveTokenID(GetSolanaBlockchainID(network), "").String()
}
