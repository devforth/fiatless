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
// for outputs of this type: the single gate on which types a deployment may
// derive its own addresses as. It says nothing about who may be paid. P2SH is
// signable only as the BIP-49 P2SH-P2WPKH whose redeem script is
// P2SHWitnessRedeemScript; getAddressType classifies every P2SH the same, so
// the signer refuses any other script per coin, by hash.
func (t BitcoinAddressType) Signable() bool {
	switch t {
	case P2PKH, P2SH, P2WPKH, P2TR:
		return true
	default:
		return false
	}
}

// P2SHWitnessRedeemScript is the only redeem script this wallet can produce:
// the version-0 P2WPKH witness program for a key it derives, wrapped by
// BIP-49. Allocation and the signer both hash it, so it exists once.
func P2SHWitnessRedeemScript(publicKey *btcec.PublicKey) []byte {
	// OP_0 OP_PUSHBYTES_20 [20-byte pubkey hash]
	return append([]byte{txscript.OP_0, txscript.OP_DATA_20},
		btcaddress.Hash160(publicKey.SerializeCompressed())...)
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
		// BIP-49: the address commits to the P2WPKH witness program, from the
		// shared constructor the signer reconstructs through. NewAddressScriptHash
		// hashes what it is given, so pass the script, not its hash.
		addr, err = btcaddress.NewAddressScriptHash(
			P2SHWitnessRedeemScript(publicKey), btcutilNetwork)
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
