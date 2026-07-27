package address

import (
	"encoding/json"
	"errors"
	"fiatless/pkg/blockchains/kernel"
	"fmt"

	btcaddress "github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
)

// BitcoinAddressType represents the type of Bitcoin address
type BitcoinAddressType int

const (
	P2PKH  BitcoinAddressType = iota // Pay-to-Public-Key-Hash (Legacy)
	P2SH                             // Pay-to-Script-Hash (SegWit wrapped)
	P2WPKH                           // Pay-to-Witness-Public-Key-Hash (Native SegWit)
	P2TR                             // Pay-to-Taproot
)

// Signable reports whether the withdrawal signer can build an unlocking script
// for outputs of this type. It is the single gate on which types a deployment
// may derive its OWN addresses as.
//
// It says nothing about who may be PAID: a customer's P2SH address decodes and
// receives normally. The asymmetry is that a P2SH scriptPubKey commits to an
// opaque script hash, so spending one needs a redeem script this wallet was
// never told and cannot reconstruct from the key alone. Allocating deposit
// addresses of a type the signer cannot unlock credits deposits and takes holds
// against coins no payout can ever move — visible only when the first
// withdrawal is attempted.
//
// pkg/blockchains/bitcoin/withdrawal is the other half of this statement, and
// its tests hold the two together for every type declared here.
func (t BitcoinAddressType) Signable() bool {
	switch t {
	case P2PKH, P2WPKH, P2TR:
		return true
	default:
		return false
	}
}

type BitcoinAddress struct {
	address     btcaddress.Address
	addressType BitcoinAddressType
	network     kernel.BitcoinNetwork
}

// NewBitcoinAddressFromString creates a Bitcoin address from a string representation
func NewBitcoinAddressFromString(addressStr string, network kernel.BitcoinNetwork) (*BitcoinAddress, error) {
	if addressStr == "" {
		return nil, errors.New("empty address")
	}

	btcutilNetwork := toBtcutilNetwork(network)

	addr, err := btcaddress.DecodeAddress(addressStr, btcutilNetwork)
	if err != nil {
		return nil, fmt.Errorf("invalid bitcoin address: %w", err)
	}

	addressType := getAddressType(addr)

	return &BitcoinAddress{
		address:     addr,
		addressType: addressType,
		network:     network,
	}, nil
}

func toBtcutilNetwork(network kernel.BitcoinNetwork) *chaincfg.Params {
	switch network {
	case kernel.BitcoinMainnet:
		return &chaincfg.MainNetParams
	case kernel.BitcoinSignet:
		return &chaincfg.SigNetParams
	default:
		return &chaincfg.MainNetParams
	}
}

// NewBitcoinAddressFromPrivateKey creates a Bitcoin address from an ECDSA private key
func NewBitcoinAddressFromPrivateKey(privateKey *btcec.PrivateKey, addressType BitcoinAddressType, network kernel.BitcoinNetwork) (*BitcoinAddress, error) {
	btcutilNetwork := toBtcutilNetwork(network)

	publicKey := privateKey.PubKey()
	pubKeyBytes := publicKey.SerializeCompressed()

	// Create the appropriate address type
	var addr btcaddress.Address
	var err error

	switch addressType {
	case P2PKH:
		pubKeyHash := btcaddress.Hash160(pubKeyBytes)
		addr, err = btcaddress.NewAddressPubKeyHash(pubKeyHash, btcutilNetwork)
	case P2SH:
		pubKeyHash := btcaddress.Hash160(pubKeyBytes)
		witnessProgram := append([]byte{0x00, 0x14}, pubKeyHash...)
		scriptHash := btcaddress.Hash160(witnessProgram)
		addr, err = btcaddress.NewAddressScriptHash(scriptHash, btcutilNetwork)
	case P2WPKH:
		pubKeyHash := btcaddress.Hash160(pubKeyBytes)
		addr, err = btcaddress.NewAddressWitnessPubKeyHash(pubKeyHash, btcutilNetwork)
	case P2TR:
		// BIP86: compute tweaked output x-only from the private key
		tweakedXOnly, errTweaked := computeBIP86TweakedXOnly(privateKey)
		if errTweaked != nil {
			return nil, fmt.Errorf("failed to compute BIP86 tweak: %w", errTweaked)
		}
		addr, err = btcaddress.NewAddressTaproot(tweakedXOnly, btcutilNetwork)
	default:
		return nil, errors.New("unsupported address type")
	}

	if err != nil {
		return nil, fmt.Errorf("failed to create address: %w", err)
	}

	return &BitcoinAddress{
		address:     addr,
		addressType: addressType,
		network:     network,
	}, nil
}

func computeBIP86TweakedXOnly(priv *btcec.PrivateKey) ([]byte, error) {
	outKey := txscript.ComputeTaprootKeyNoScript(priv.PubKey())
	return schnorr.SerializePubKey(outKey), nil
}

// String returns the string representation of the Bitcoin address
func (a *BitcoinAddress) String() string {
	return a.address.String()
}

// Bytes returns the raw bytes of the address
func (a *BitcoinAddress) Bytes() []byte {
	return a.address.ScriptAddress()
}

// GetAddressType returns the type of the Bitcoin address
func (a *BitcoinAddress) GetAddressType() BitcoinAddressType {
	return a.addressType
}

// GetNetwork returns the network parameters for this address
func (a *BitcoinAddress) GetNetwork() kernel.BitcoinNetwork {
	return a.network
}

// IsMainNet returns true if the address is for mainnet
func (a *BitcoinAddress) IsMainNet() bool {
	return a.network == kernel.BitcoinMainnet
}

// IsTestNet returns true if the address is for testnet
func (a *BitcoinAddress) IsTestNet() bool {
	return a.network == kernel.BitcoinSignet
}

// IsRegTest returns true if the address is for regtest
func (a *BitcoinAddress) IsRegTest() bool {
	return a.network == kernel.BitcoinSignet
}

// GetScriptPubKey returns the script public key for this address
func (a *BitcoinAddress) GetScriptPubKey() ([]byte, error) {
	return txscript.PayToAddrScript(a.address)
}

// Validate validates the Bitcoin address
func (a *BitcoinAddress) Validate() error {
	if a.address == nil {
		return errors.New("address is nil")
	}

	// Check if address is valid for the network
	if !a.address.IsForNet(toBtcutilNetwork(a.network)) {
		return fmt.Errorf("address is not valid for network %s", a.network)
	}

	return nil
}

// MarshalJSON implements json.Marshaler
func (a BitcoinAddress) MarshalJSON() ([]byte, error) {
	return json.Marshal(a.String())
}

// getAddressType determines the address type from a Bitcoin address.
func getAddressType(addr btcaddress.Address) BitcoinAddressType {
	switch addr.(type) {
	case *btcaddress.AddressTaproot:
		return P2TR
	case *btcaddress.AddressPubKeyHash:
		return P2PKH
	case *btcaddress.AddressScriptHash:
		return P2SH
	case *btcaddress.AddressWitnessPubKeyHash:
		return P2WPKH
	default:
		return P2PKH // Default to P2PKH for unknown types
	}
}
