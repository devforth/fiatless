package address

import (
	"crypto/ecdsa"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type EthereumAddress = common.Address

func NewEthereumAddressFromPrivateKey(privateKey *ecdsa.PrivateKey) (*EthereumAddress, error) {
	publicKey := privateKey.Public()
	publicKeyECDSA, ok := publicKey.(*ecdsa.PublicKey)
	if !ok {
		return nil, errors.New("error casting public key to ECDSA")
	}

	address := crypto.PubkeyToAddress(*publicKeyECDSA)
	return &address, nil
}

func NewEthereumAddressFromString(addressString string) (*EthereumAddress, error) {
	// common.HexToAddress never errors and pads or truncates garbage into a wrong address; check the shape first.
	if !common.IsHexAddress(addressString) {
		return nil, errors.New("invalid Ethereum address")
	}
	address := common.HexToAddress(addressString)

	// Mixed case means EIP-55: verify it so a typo is refused; all-lower and all-upper carry no checksum.
	body := strings.TrimPrefix(strings.TrimPrefix(addressString, "0x"), "0X")
	if strings.ToLower(body) != body && strings.ToUpper(body) != body && address.Hex() != "0x"+body {
		return nil, errors.New("invalid Ethereum address checksum")
	}

	return &address, nil
}
