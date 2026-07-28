package withdrawaldestination

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"

	btcbase58 "github.com/btcsuite/btcd/address/v2/base58"
	"github.com/mr-tron/base58"

	"fiatless/internal/models"
)

const (
	bitcoinMainnetP2PKH  = "1MirQ9bwyQcGVJPwKUgapu5ouK2E2Ey4gX"
	bitcoinMainnetP2SH   = "3QJmV3qfvL9SuYo34YihAf3sRCW3qSinyC"
	bitcoinMainnetP2WPKH = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
	bitcoinMainnetP2TR   = "bc1p5cyxnuxmeuwuvkwfem96lqzszd02n6xdcjrs20cac6yqjjwudpxqkedrcr"
	bitcoinSignetP2PKH   = "mrX9vMRYLfVy1BnZbc5gZjuyaqH3ZW2ZHz"
	bitcoinSignetP2SH    = "2NBFNJTktNa7GZusGbDbGKRZTxdK9VVez3n"
	bitcoinSignetP2WPKH  = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"

	evmChecksummed = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	evmLower       = "0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaed"

	tronZero        = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
	tronUSDT        = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	solanaUSDC      = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	solanaSystem    = "11111111111111111111111111111111"
	xrplAccount     = "r9cZA1mLK5R5Am25ArfXFmqgNwjZgnfk59"
	xrplAccountTwo  = "rf1BiGeXwwQoi8Z2ueFYTEXSwuJYfV2Jpn"
	xrplAccountZero = "rrrrrrrrrrrrrrrrrrrrrhoLvTp"
)

func baseConfig[N ~string](chain string, network N, standard models.AssetStandard, destinationType models.WithdrawalDestinationType, address string) Config {
	return Config{
		ChainCode:       chain,
		Network:         models.BlockchainNetwork(network),
		AssetStandard:   standard,
		DestinationType: destinationType,
		Address:         address,
	}
}

func bitcoinConfig(network models.BitcoinNetwork, address string) Config {
	return baseConfig("bitcoin", models.BlockchainNetwork(network), models.AssetStandardNative, models.WithdrawalDestinationAddress, address)
}

func TestValidateBitcoinGoldenAddressTypes(t *testing.T) {
	tests := []struct {
		name      string
		network   models.BitcoinNetwork
		input     string
		canonical string
		kind      AddressType
	}{
		{"mainnet P2PKH", models.BitcoinMainnet, bitcoinMainnetP2PKH, bitcoinMainnetP2PKH, AddressTypeBitcoinP2PKH},
		{"mainnet P2SH", models.BitcoinMainnet, bitcoinMainnetP2SH, bitcoinMainnetP2SH, AddressTypeBitcoinP2SH},
		{"mainnet P2WPKH", models.BitcoinMainnet, bitcoinMainnetP2WPKH, bitcoinMainnetP2WPKH, AddressTypeBitcoinBech32},
		{"uppercase P2WPKH canonicalizes", models.BitcoinMainnet, strings.ToUpper(bitcoinMainnetP2WPKH), bitcoinMainnetP2WPKH, AddressTypeBitcoinBech32},
		{"mainnet P2TR", models.BitcoinMainnet, bitcoinMainnetP2TR, bitcoinMainnetP2TR, AddressTypeBitcoinP2TR},
		// Signet shares the standard Bitcoin testnet Base58 prefixes and tb HRP.
		{"signet P2PKH", models.BitcoinSignet, bitcoinSignetP2PKH, bitcoinSignetP2PKH, AddressTypeBitcoinP2PKH},
		{"signet P2SH", models.BitcoinSignet, bitcoinSignetP2SH, bitcoinSignetP2SH, AddressTypeBitcoinP2SH},
		{"signet P2WPKH", models.BitcoinSignet, bitcoinSignetP2WPKH, bitcoinSignetP2WPKH, AddressTypeBitcoinBech32},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := Validate(bitcoinConfig(test.network, test.input))
			if err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			if got.CanonicalAddress != test.canonical || got.AddressType != test.kind || got.Tag != nil || got.Memo != nil {
				t.Fatalf("Validate() = %#v, want address=%q type=%q tag/memo=nil", got, test.canonical, test.kind)
			}
		})
	}
}

func TestValidateBitcoinRejectsWrongNetworkAndUnsupportedScripts(t *testing.T) {
	tests := []struct {
		name    string
		network models.BitcoinNetwork
		address string
		wantErr error
	}{
		{"mainnet Base58 on signet", models.BitcoinSignet, bitcoinMainnetP2PKH, ErrWrongNetwork},
		{"signet Base58 on mainnet", models.BitcoinMainnet, bitcoinSignetP2PKH, ErrWrongNetwork},
		{"mainnet Bech32 on signet", models.BitcoinSignet, bitcoinMainnetP2WPKH, ErrWrongNetwork},
		{"signet Bech32 on mainnet", models.BitcoinMainnet, bitcoinSignetP2WPKH, ErrWrongNetwork},
		{"P2WSH is outside v1", models.BitcoinMainnet, "bc1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3qccfmv3", ErrUnsupportedType},
		{"pay-to-anchor is outside v1", models.BitcoinMainnet, "bc1pfeessrawgf", ErrUnsupportedType},
		{"raw pay-to-pubkey is outside v1", models.BitcoinMainnet, "02192d74d0cb94344c9569c2e77901573d8d7903c3ebec3a957724895dca52c6b4", ErrUnsupportedType},
		{"bad checksum", models.BitcoinMainnet, "1MirQ9bwyQcGVJPwKUgapu5ouK2E2Ey4gY", ErrInvalidAddress},
		{"mixed-case Bech32", models.BitcoinMainnet, "bC1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7KV8F3T4", ErrInvalidAddress},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Validate(bitcoinConfig(test.network, test.address))
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("Validate() error = %v, want errors.Is(%v)", err, test.wantErr)
			}
		})
	}
}

func TestValidateEVMFamiliesAndChecksumPolicies(t *testing.T) {
	tests := []Config{
		baseConfig("ethereum", models.EthereumMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed),
		baseConfig("bsc", models.BSCTestnet, models.AssetStandardEVMERC20, models.WithdrawalDestinationAddress, evmChecksummed),
		baseConfig("evm-137", "EVM", models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed),
		baseConfig("evm-42161", "EVM", models.AssetStandardEVMERC20, models.WithdrawalDestinationAddress, evmChecksummed),
	}
	for _, config := range tests {
		t.Run(config.ChainCode, func(t *testing.T) {
			got, err := Validate(config)
			if err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
			if got.CanonicalAddress != evmChecksummed || got.AddressType != AddressTypeEVMHex {
				t.Fatalf("Validate() = %#v", got)
			}
		})
	}

	strict := baseConfig("ethereum", models.EthereumMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, evmLower)
	if _, err := Validate(strict); !errors.Is(err, ErrInvalidChecksum) {
		t.Fatalf("checksum-required lowercase error = %v, want ErrInvalidChecksum", err)
	}

	compat := strict
	compat.EVMChecksumPolicy = EVMChecksumWhenMixed
	for _, input := range []string{evmLower, "0x5AAEB6053F3E94C9B9A09F33669435E7EF1BEAED", evmChecksummed} {
		compat.Address = input
		got, err := Validate(compat)
		if err != nil {
			t.Fatalf("compatibility Validate(%q) error = %v", input, err)
		}
		if got.CanonicalAddress != evmChecksummed {
			t.Fatalf("compatibility Validate(%q) address = %q, want %q", input, got.CanonicalAddress, evmChecksummed)
		}
	}

	compat.Address = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAED"
	if _, err := Validate(compat); !errors.Is(err, ErrInvalidChecksum) || !errors.Is(err, ErrInvalidAddress) {
		t.Fatalf("invalid mixed checksum error = %v, want ErrInvalidChecksum and ErrInvalidAddress", err)
	}
}

func TestValidateEVMRequiresStrictTwentyByteHex(t *testing.T) {
	config := baseConfig("ethereum", models.EthereumMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, "")
	config.EVMChecksumPolicy = EVMChecksumWhenMixed
	invalid := []string{
		"",
		" " + evmChecksummed,
		evmChecksummed + " ",
		strings.TrimPrefix(evmChecksummed, "0x"),
		"0X" + strings.TrimPrefix(evmChecksummed, "0x"),
		"0x1234",
		"0x5aaeb6053f3e94c9b9a09f33669435e7ef1beae",
		"0x5aaeb6053f3e94c9b9a09f33669435e7ef1beaedd",
		"0x5aaeb6053f3e94c9b9a09f33669435e7ef1beag",
	}
	for _, input := range invalid {
		t.Run(input, func(t *testing.T) {
			config.Address = input
			_, err := Validate(config)
			if !errors.Is(err, ErrInvalidAddress) {
				t.Fatalf("Validate(%q) error = %v, want ErrInvalidAddress", input, err)
			}
		})
	}
}

func TestValidateRejectsKnownZeroAndSystemDestinations(t *testing.T) {
	zeroEVM := "0x0000000000000000000000000000000000000000"
	tests := []Config{
		baseConfig("ethereum", models.EthereumMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, zeroEVM),
		baseConfig("tron", models.TronMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, tronZero),
		baseConfig("solana", models.SolanaMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, solanaSystem),
		baseConfig("xrpl", models.XRPLMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, xrplAccountZero),
	}
	for _, config := range tests {
		t.Run(config.ChainCode, func(t *testing.T) {
			_, err := Validate(config)
			if !errors.Is(err, ErrUnsafeDestination) {
				t.Fatalf("Validate(%q) error = %v, want ErrUnsafeDestination", config.Address, err)
			}
		})
	}
}

func TestValidateTronBase58CheckGoldenAndPrefix(t *testing.T) {
	for _, input := range []string{tronUSDT} {
		config := baseConfig("tron", models.TronMainnet, models.AssetStandardTronTRC20, models.WithdrawalDestinationAddress, input)
		got, err := Validate(config)
		if err != nil {
			t.Fatalf("Validate(%q) error = %v", input, err)
		}
		if got.CanonicalAddress != input || got.AddressType != AddressTypeTronBase58 {
			t.Fatalf("Validate(%q) = %#v", input, got)
		}
	}

	config := baseConfig("tron", models.TronTestnetNile, models.AssetStandardNative, models.WithdrawalDestinationAddress, "")
	// A Bitcoin P2PKH address has a valid Base58Check payload of the right
	// length. It must still fail because its version is 0x00 rather than 0x41.
	for _, wrongVersion := range []string{bitcoinMainnetP2PKH, btcbase58.CheckEncode(make([]byte, 20), 0x42)} {
		config.Address = wrongVersion
		_, err := Validate(config)
		if !errors.Is(err, ErrWrongNetwork) {
			t.Fatalf("Validate(%q) error = %v, want ErrWrongNetwork", wrongVersion, err)
		}
	}

	for _, input := range []string{
		tronUSDT[:len(tronUSDT)-1] + "1",
		"0" + tronUSDT[1:],
		btcbase58.CheckEncode(make([]byte, 19), tronAccountVersion),
	} {
		config.Address = input
		_, err := Validate(config)
		if !errors.Is(err, ErrInvalidAddress) {
			t.Fatalf("Validate(%q) error = %v, want ErrInvalidAddress", input, err)
		}
	}
}

func TestValidateSolanaBase58PublicKeyGolden(t *testing.T) {
	tests := []Config{
		baseConfig("solana", models.SolanaMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, solanaUSDC),
		baseConfig("solana", models.SolanaDevnet, models.AssetStandardSolanaSPL, models.WithdrawalDestinationWalletOwner, solanaUSDC),
		baseConfig("solana", models.SolanaMainnet, models.AssetStandardSolanaToken2022, models.WithdrawalDestinationWalletOwner, solanaUSDC),
	}
	for _, config := range tests {
		got, err := Validate(config)
		if err != nil {
			t.Fatalf("Validate(%q) error = %v", config.Address, err)
		}
		if got.CanonicalAddress != config.Address || got.AddressType != AddressTypeSolanaBase58 {
			t.Fatalf("Validate(%q) = %#v", config.Address, got)
		}
	}

	config := tests[1]
	for _, input := range []string{
		"0PjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
		base58.Encode(make([]byte, 31)),
		base58.Encode(make([]byte, 33)),
		solanaUSDC + " ",
	} {
		config.Address = input
		_, err := Validate(config)
		if !errors.Is(err, ErrInvalidAddress) {
			t.Fatalf("Validate(%q) error = %v, want ErrInvalidAddress", input, err)
		}
	}
}

func TestValidateXRPLClassicAddressAndDestinationTag(t *testing.T) {
	for _, standard := range []models.AssetStandard{models.AssetStandardNative, models.AssetStandardXRPLIssued} {
		config := baseConfig("xrpl", models.XRPLMainnet, standard, models.WithdrawalDestinationAddress, xrplAccount)
		got, err := Validate(config)
		if err != nil {
			t.Fatalf("Validate(%q) error = %v", standard, err)
		}
		if got.CanonicalAddress != xrplAccount || got.AddressType != AddressTypeXRPLClassic || got.Tag != nil {
			t.Fatalf("Validate(%q) = %#v", standard, got)
		}
	}

	config := baseConfig("xrpl", models.XRPLTestnet, models.AssetStandardXRPLIssued, models.WithdrawalDestinationAddress, xrplAccountTwo)
	for _, tag := range []int64{0, 1, math.MaxUint32} {
		inputTag := tag
		config.Tag = &inputTag
		got, err := Validate(config)
		if err != nil {
			t.Fatalf("Validate(tag=%d) error = %v", tag, err)
		}
		if got.Tag == nil || *got.Tag != tag {
			t.Fatalf("Validate(tag=%d) tag = %v", tag, got.Tag)
		}
		inputTag++
		if *got.Tag != tag {
			t.Fatal("Validate retained the caller's mutable tag pointer")
		}
	}

	config.Tag = nil
	config.RequireXRPLDestinationTag = true
	if _, err := Validate(config); !errors.Is(err, ErrTagRequired) {
		t.Fatalf("required tag error = %v, want ErrTagRequired", err)
	}
	config.RequireXRPLDestinationTag = false
	for _, tag := range []int64{-1, int64(math.MaxUint32) + 1} {
		config.Tag = &tag
		_, err := Validate(config)
		if !errors.Is(err, ErrInvalidTag) {
			t.Fatalf("Validate(tag=%d) error = %v, want ErrInvalidTag", tag, err)
		}
	}
}

func TestValidateXRPLRejectsNonClassicAndBadChecksum(t *testing.T) {
	config := baseConfig("xrpl", models.XRPLMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, "")
	for _, input := range []string{
		// X-addresses can embed a tag. v1 deliberately requires a classic
		// address and carries the optional uint32 tag separately.
		"XV5sbjUmgPpvXv4ixFWZ5ptAYZ6PD2m4Er6SnvjVLpMWPjR",
		xrplAccount[:len(xrplAccount)-1] + "1",
		"r",
		" " + xrplAccount,
	} {
		config.Address = input
		_, err := Validate(config)
		if !errors.Is(err, ErrInvalidAddress) {
			t.Fatalf("Validate(%q) error = %v, want ErrInvalidAddress", input, err)
		}
	}
}

func TestValidateAssetAndDestinationTypeCompatibility(t *testing.T) {
	tests := []struct {
		name    string
		config  Config
		wantErr error
	}{
		{"Bitcoin ERC20", baseConfig("bitcoin", models.BitcoinMainnet, models.AssetStandardEVMERC20, models.WithdrawalDestinationAddress, bitcoinMainnetP2PKH), ErrAssetNotAllowed},
		{"EVM TRC20", baseConfig("ethereum", models.EthereumMainnet, models.AssetStandardTronTRC20, models.WithdrawalDestinationAddress, evmChecksummed), ErrAssetNotAllowed},
		{"TRON TRC10 is not v1", baseConfig("tron", models.TronMainnet, models.AssetStandardTronTRC10, models.WithdrawalDestinationAddress, tronUSDT), ErrAssetNotAllowed},
		{"Solana XRPL issued", baseConfig("solana", models.SolanaMainnet, models.AssetStandardXRPLIssued, models.WithdrawalDestinationAddress, solanaUSDC), ErrAssetNotAllowed},
		{"XRPL SPL", baseConfig("xrpl", models.XRPLMainnet, models.AssetStandardSolanaSPL, models.WithdrawalDestinationAddress, xrplAccount), ErrAssetNotAllowed},
		{"Bitcoin wallet owner", baseConfig("bitcoin", models.BitcoinMainnet, models.AssetStandardNative, models.WithdrawalDestinationWalletOwner, bitcoinMainnetP2PKH), ErrDestinationType},
		{"EVM token account", baseConfig("bsc", models.BSCMainnet, models.AssetStandardEVMERC20, models.WithdrawalDestinationTokenAccount, evmChecksummed), ErrDestinationType},
		{"TRON wallet owner", baseConfig("tron", models.TronMainnet, models.AssetStandardTronTRC20, models.WithdrawalDestinationWalletOwner, tronUSDT), ErrDestinationType},
		{"XRPL token account", baseConfig("xrpl", models.XRPLMainnet, models.AssetStandardXRPLIssued, models.WithdrawalDestinationTokenAccount, xrplAccount), ErrDestinationType},
		{"Solana native wallet owner", baseConfig("solana", models.SolanaMainnet, models.AssetStandardNative, models.WithdrawalDestinationWalletOwner, solanaUSDC), ErrDestinationType},
		{"Solana SPL ambiguous address", baseConfig("solana", models.SolanaMainnet, models.AssetStandardSolanaSPL, models.WithdrawalDestinationAddress, solanaUSDC), ErrDestinationType},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Validate(test.config)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("Validate() error = %v, want errors.Is(%v)", err, test.wantErr)
			}
		})
	}
}

func TestValidateTagAndMemoFailClosed(t *testing.T) {
	tag := int64(0)
	configs := []Config{
		bitcoinConfig(models.BitcoinMainnet, bitcoinMainnetP2PKH),
		baseConfig("ethereum", models.EthereumMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed),
		baseConfig("tron", models.TronMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, tronUSDT),
		baseConfig("solana", models.SolanaMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, solanaUSDC),
	}
	for _, config := range configs {
		config.Tag = &tag
		_, err := Validate(config)
		if !errors.Is(err, ErrTagNotAllowed) {
			t.Fatalf("Validate(%s with tag) error = %v, want ErrTagNotAllowed", config.ChainCode, err)
		}
	}

	memo := "invoice-42"
	configs = append(configs, baseConfig("xrpl", models.XRPLMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, xrplAccount))
	for _, config := range configs {
		config.Tag = nil
		config.Memo = &memo
		_, err := Validate(config)
		if !errors.Is(err, ErrMemoNotAllowed) {
			t.Fatalf("Validate(%s with memo) error = %v, want ErrMemoNotAllowed", config.ChainCode, err)
		}
	}
}

func TestValidateRejectsUnknownOrMismatchedChainConfiguration(t *testing.T) {
	tests := []struct {
		name    string
		config  Config
		wantErr error
	}{
		{"unknown chain", baseConfig("cosmos", "MAINNET", models.AssetStandardNative, models.WithdrawalDestinationAddress, "irrelevant"), ErrUnsupportedChain},
		{"chain code padded", baseConfig(" ethereum", models.EthereumMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed), ErrUnsupportedChain},
		{"dynamic ID missing", baseConfig("evm-", "EVM", models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed), ErrUnsupportedChain},
		{"dynamic ID zero", baseConfig("evm-0", "EVM", models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed), ErrUnsupportedChain},
		{"dynamic ID leading zero", baseConfig("evm-01", "EVM", models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed), ErrUnsupportedChain},
		{"dynamic ID signed", baseConfig("evm--1", "EVM", models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed), ErrUnsupportedChain},
		{"dynamic ID text", baseConfig("evm-base", "EVM", models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed), ErrUnsupportedChain},
		{"dynamic ID overflow", baseConfig("evm-"+strconv.FormatUint(math.MaxUint64, 10), "EVM", models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed), ErrUnsupportedChain},
		{"Bitcoin network omitted", baseConfig("bitcoin", "", models.AssetStandardNative, models.WithdrawalDestinationAddress, bitcoinMainnetP2PKH), ErrInvalidConfiguration},
		{"Bitcoin regtest unsupported", baseConfig("bitcoin", "REGTEST", models.AssetStandardNative, models.WithdrawalDestinationAddress, bitcoinMainnetP2PKH), ErrInvalidConfiguration},
		{"Ethereum EVM marker", baseConfig("ethereum", "EVM", models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed), ErrInvalidConfiguration},
		{"dynamic mainnet marker", baseConfig("evm-137", "MAINNET", models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed), ErrInvalidConfiguration},
		{"TRON devnet", baseConfig("tron", "DEVNET", models.AssetStandardNative, models.WithdrawalDestinationAddress, tronUSDT), ErrInvalidConfiguration},
		{"unknown asset standard", baseConfig("ethereum", models.EthereumMainnet, "evm_erc721", models.WithdrawalDestinationAddress, evmChecksummed), ErrInvalidConfiguration},
		{"empty destination type", baseConfig("ethereum", models.EthereumMainnet, models.AssetStandardNative, "", evmChecksummed), ErrDestinationType},
		{"unsupported EVM checksum policy", func() Config {
			c := baseConfig("ethereum", models.EthereumMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed)
			c.EVMChecksumPolicy = 99
			return c
		}(), ErrInvalidConfiguration},
		{"EVM policy on TRON", func() Config {
			c := baseConfig("tron", models.TronMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, tronUSDT)
			c.EVMChecksumPolicy = EVMChecksumWhenMixed
			return c
		}(), ErrInvalidConfiguration},
		{"XRPL tag policy on EVM", func() Config {
			c := baseConfig("ethereum", models.EthereumMainnet, models.AssetStandardNative, models.WithdrawalDestinationAddress, evmChecksummed)
			c.RequireXRPLDestinationTag = true
			return c
		}(), ErrInvalidConfiguration},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Validate(test.config)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("Validate() error = %v, want errors.Is(%v)", err, test.wantErr)
			}
		})
	}
}

// TestSolanaTokenAccountDestinationsAreRefused.
//
// The API used to accept an explicit token-account destination while outbound
// discarded destination_type and always derived an associated token account
// from whatever address was supplied. An address that was already a derived
// token account was therefore taken as an OWNER seed, and the transfer went to
// a different account than the one the caller named.
//
// v1 destinations are owner addresses. The database refuses the row as well,
// so this refusal is what turns that into an error the caller can act on
// rather than a failed insert.
func TestSolanaTokenAccountDestinationsAreRefused(t *testing.T) {
	for _, standard := range []models.AssetStandard{
		models.AssetStandardSolanaSPL,
		models.AssetStandardSolanaToken2022,
	} {
		config := baseConfig("solana", models.SolanaMainnet, standard,
			models.WithdrawalDestinationTokenAccount, solanaUSDC)
		if _, err := Validate(config); !errors.Is(err, ErrDestinationType) {
			t.Fatalf("%s token_account destination = %v, want ErrDestinationType", standard, err)
		}
		// The owner form of the same request is still accepted, so this is a
		// refusal of one destination type and not of the asset.
		config.DestinationType = models.WithdrawalDestinationWalletOwner
		if _, err := Validate(config); err != nil {
			t.Fatalf("%s owner destination was refused: %v", standard, err)
		}
	}
}
