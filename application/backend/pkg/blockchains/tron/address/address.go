package address

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/ethereum/go-ethereum/crypto"
)

type TronAddress struct {
	raw []byte
}

func NewTronAddressFromBase58(address string) (*TronAddress, error) {
	if address == "" {
		return nil, errors.New("empty address")
	}

	decoded, _, err := base58.CheckDecode(address)
	if err != nil {
		return nil, fmt.Errorf("base58check decode error: %w", err)
	}

	if len(decoded) == 20 {
		decoded = append([]byte{0x41}, decoded...)
	}

	if len(decoded) != 21 {
		return nil, fmt.Errorf("invalid address length: got %d, want 21", len(decoded))
	}

	if decoded[0] != 0x41 {
		return nil, fmt.Errorf("invalid address prefix: got 0x%x, want 0x41", decoded[0])
	}

	addr := &TronAddress{
		raw: decoded,
	}

	if err := addr.Validate(); err != nil {
		return nil, err
	}

	return addr, nil
}

func NewTronAddressFromBytes(address []byte) (*TronAddress, error) {
	return &TronAddress{
		raw: address,
	}, nil
}

func NewTronAddressFromPrivateKey(privateKey *ecdsa.PrivateKey) (*TronAddress, error) {
	// The same 20 bytes as the Ethereum address: keccak256 of the uncompressed
	// public key, last 20 bytes, behind Tron's 0x41 prefix.
	evmAddress := crypto.PubkeyToAddress(privateKey.PublicKey)
	return &TronAddress{
		raw: append([]byte{0x41}, evmAddress.Bytes()...),
	}, nil
}

func (a *TronAddress) Bytes() []byte {
	return a.raw
}

func (a *TronAddress) Hex() string {
	return hex.EncodeToString(a.raw)
}

func (a *TronAddress) Equals(other *TronAddress) bool {
	return bytes.Equal(a.raw, other.raw)
}

func (a *TronAddress) String() string {
	firstHash := sha256.Sum256(a.raw)
	secondHash := sha256.Sum256(firstHash[:])

	rawWithChecksum := append(a.raw, secondHash[:4]...)

	return base58.Encode(rawWithChecksum)
}

func (a *TronAddress) Raw() []byte {
	return a.raw
}

func (a *TronAddress) Validate() error {
	if len(a.raw) != 21 {
		return fmt.Errorf("invalid address length: got %d, want 21", len(a.raw))
	}
	if a.raw[0] != 0x41 {
		return fmt.Errorf("invalid address prefix: got 0x%x, want 0x41", a.raw[0])
	}
	return nil
}

func (a TronAddress) MarshalJSON() ([]byte, error) {
	return json.Marshal(a.String())
}

func (a *TronAddress) UnmarshalJSON(data []byte) error {
	var str string
	if err := json.Unmarshal(data, &str); err != nil {
		return err
	}

	addr, err := NewTronAddressFromBase58(str)
	if err != nil {
		return err
	}

	a.raw = addr.raw
	return nil
}
