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
// It says nothing about who may be PAID: any address decodes and receives
// normally. It is about what can be SPENT, and allocating deposit addresses of
// a type the signer cannot unlock credits deposits and takes holds against
// coins no payout can ever move — visible only when the first withdrawal is
// attempted.
//
// P2SH is the type that needs the qualification. As a WALLET type it means
// exactly one thing here — the P2SH-P2WPKH of BIP-49, whose redeem script is
// P2SHWitnessRedeemScript below and is a pure function of the key — so it is
// signable. It does not mean "any P2SH": an output committing to some other
// script is one this wallet was never told and cannot reconstruct, and the
// signer refuses it per coin, by hash, rather than by type. getAddressType
// classifies both as P2SH, which is why the per-coin check is where the
// fail-closed answer lives.
//
// pkg/blockchains/bitcoin/withdrawal is the other half of this statement, and
// its tests hold the two together for every type declared here.
func (t BitcoinAddressType) Signable() bool {
	switch t {
	case P2PKH, P2SH, P2WPKH, P2TR:
		return true
	default:
		return false
	}
}

// P2SHWitnessRedeemScript is the ONLY redeem script this wallet can produce: the
// version-0 P2WPKH witness program for a key it derives, wrapped by BIP-49.
//
// Allocation hashes it to build the address and the signer hashes it to decide
// whether a coin is spendable, so it exists once rather than twice. Two spellings
// of "the redeem script" that drifted would make an address the wallet allocated
// unspendable by the wallet that allocated it.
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
		// BIP-49: the script this address commits to is the P2WPKH witness
		// program, from the shared constructor the signer also reconstructs
		// through.
		//
		// NewAddressScriptHash HASHES what it is given. This previously passed a
		// Hash160 of the program, producing an address committed to
		// Hash160(Hash160(program)) — allocatable, receivable, and spendable by
		// nobody, because no redeem script hashes to it. Pass the script.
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
