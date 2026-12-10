package withdrawaldestination

import (
	"errors"
	"strings"
	"testing"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

// The contract refuses known burn addresses, not only each family's all-zero one: Solana's incinerator,
// XRPL's other black holes, EVM's 0x…dEaD and Bitcoin's eater and all-zero programs, in any spelling the validator
// would otherwise accept.
func TestKnownBurnAddressesAreRefused(t *testing.T) {
	for _, burn := range []Config{
		baseConfig("solana", models.SolanaDevnet, models.AssetStandardNative, models.WithdrawalDestinationAddress,
			SolanaIncinerator),
		baseConfig("solana", models.SolanaMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress,
			SolanaIncinerator),
		baseConfig("solana", models.SolanaMainnet, models.AssetStandardSolanaSPL, models.WithdrawalDestinationWalletOwner,
			SolanaIncinerator),
		baseConfig("xrpl", models.XRPLTestnet, models.AssetStandardNative, models.WithdrawalDestinationAddress,
			"rrrrrrrrrrrrrrrrrrrrBZbvji"),
		baseConfig("xrpl", models.XRPLMainnet, models.AssetStandardXRPLIssued, models.WithdrawalDestinationAddress,
			"rrrrrrrrrrrrrrrrrNAMEtxvNvQ"),
		baseConfig("xrpl", models.XRPLMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress,
			"rrrrrrrrrrrrrrrrrrrn5RM1rHd"),
		baseConfig("ethereum", models.EthereumMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress,
			"0x000000000000000000000000000000000000dEaD"),
		baseConfig("bsc", models.BSCMainnet, models.AssetStandardEVMERC20, models.WithdrawalDestinationAddress,
			strings.ToLower("0x000000000000000000000000000000000000dEaD")),
		bitcoinConfig(models.BitcoinMainnet, "1BitcoinEaterAddressDontSendf59kuE"),
	} {
		if result, err := Validate(burn); !errors.Is(err, ErrUnsafeDestination) {
			t.Errorf("%s %s = %q, %v; want ErrUnsafeDestination", burn.ChainCode, burn.Address,
				result.CanonicalAddress, err)
		}
	}
	// Bitcoin's all-zero hash or program, of every address type, on either network.
	for network, params := range map[models.BitcoinNetwork]*chaincfg.Params{
		models.BitcoinMainnet: &chaincfg.MainNetParams, models.BitcoinSignet: &chaincfg.SigNetParams,
	} {
		pkh, _ := btcaddress.NewAddressPubKeyHash(make([]byte, 20), params)
		sh, _ := btcaddress.NewAddressScriptHashFromHash(make([]byte, 20), params)
		wpkh, _ := btcaddress.NewAddressWitnessPubKeyHash(make([]byte, 20), params)
		wsh, _ := btcaddress.NewAddressWitnessScriptHash(make([]byte, 32), params)
		tr, _ := btcaddress.NewAddressTaproot(make([]byte, 32), params)
		for _, address := range []btcaddress.Address{pkh, sh, wpkh, wsh, tr} {
			if result, err := Validate(bitcoinConfig(network, address.EncodeAddress())); !errors.Is(err,
				ErrUnsafeDestination) {
				t.Errorf("bitcoin %s %s = %q, %v; want ErrUnsafeDestination", network, address.EncodeAddress(),
					result.CanonicalAddress, err)
			}
		}
	}
	// Their neighbours stay payable.
	for _, payable := range []Config{
		baseConfig("xrpl", models.XRPLMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress,
			"rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"),
		baseConfig("ethereum", models.EthereumMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress,
			"0x000000000000000000000000000000000000bEEF"),
	} {
		if _, err := Validate(payable); err != nil {
			t.Errorf("%s %s = %v; want it payable", payable.ChainCode, payable.Address, err)
		}
	}
}
