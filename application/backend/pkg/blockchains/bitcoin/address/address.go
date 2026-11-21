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

type BitcoinAddressType int

const (
	P2PKH BitcoinAddressType = iota
	P2SH
	P2WPKH
	P2TR
)

// Which types a deployment may derive its own addresses as (not who may be paid); P2SH only as BIP-49. Never P2PKH:
// a legacy signature does not commit to the coin's amount.
func (t BitcoinAddressType) Signable() bool {
	switch t {
	case P2SH, P2WPKH, P2TR:
		return true
	default:
		return false
	}
}

// The one redeem script this wallet produces; allocation and the signer must both use it.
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

func NewBitcoinAddressFromPrivateKey(privateKey *btcec.PrivateKey, addressType BitcoinAddressType, network kernel.BitcoinNetwork) (*BitcoinAddress, error) {
	btcutilNetwork := toBtcutilNetwork(network)

	publicKey := privateKey.PubKey()
	pubKeyBytes := publicKey.SerializeCompressed()

	var addr btcaddress.Address
	var err error

	switch addressType {
	case P2PKH:
		pubKeyHash := btcaddress.Hash160(pubKeyBytes)
		addr, err = btcaddress.NewAddressPubKeyHash(pubKeyHash, btcutilNetwork)
	case P2SH:
		// NewAddressScriptHash hashes its input, so pass the script, not its hash.
		addr, err = btcaddress.NewAddressScriptHash(
			P2SHWitnessRedeemScript(publicKey), btcutilNetwork)
	case P2WPKH:
		pubKeyHash := btcaddress.Hash160(pubKeyBytes)
		addr, err = btcaddress.NewAddressWitnessPubKeyHash(pubKeyHash, btcutilNetwork)
	case P2TR:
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

func (a *BitcoinAddress) String() string {
	return a.address.String()
}

func (a *BitcoinAddress) Bytes() []byte {
	return a.address.ScriptAddress()
}

func (a *BitcoinAddress) GetAddressType() BitcoinAddressType {
	return a.addressType
}

func (a *BitcoinAddress) GetNetwork() kernel.BitcoinNetwork {
	return a.network
}

func (a *BitcoinAddress) IsMainNet() bool {
	return a.network == kernel.BitcoinMainnet
}

func (a *BitcoinAddress) IsTestNet() bool {
	return a.network == kernel.BitcoinSignet
}

func (a *BitcoinAddress) IsRegTest() bool {
	return a.network == kernel.BitcoinSignet
}

func (a *BitcoinAddress) GetScriptPubKey() ([]byte, error) {
	return txscript.PayToAddrScript(a.address)
}

func (a *BitcoinAddress) Validate() error {
	if a.address == nil {
		return errors.New("address is nil")
	}

	if !a.address.IsForNet(toBtcutilNetwork(a.network)) {
		return fmt.Errorf("address is not valid for network %s", a.network)
	}

	return nil
}

func (a BitcoinAddress) MarshalJSON() ([]byte, error) {
	return json.Marshal(a.String())
}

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
		return P2PKH
	}
}
