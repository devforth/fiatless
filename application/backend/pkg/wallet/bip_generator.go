package wallet

import (
	"crypto/ecdsa"
	"fmt"

	"fiatless/pkg/utils"

	"github.com/tyler-smith/go-bip32"
)

// BIP purpose values (hardened) for the supported derivation schemes.
const (
	bip44Purpose uint32 = 0x8000002C
	bip84Purpose uint32 = 0x80000054
	bip86Purpose uint32 = 0x80000056
)

// bipKeyGenerator derives keys for a BIP-44-style path
// (m/purpose'/coin'/account'/chain/index). It implements KeyGenerator for
// any of the supported purposes (BIP-44, BIP-84, BIP-86), which differ only
// by the hardened purpose value and the number shown in the path string.
type bipKeyGenerator struct {
	mnemonic   string
	passphrase string
	purpose    uint32 // hardened purpose value passed to key derivation
	pathNumber uint32 // human-readable purpose number used in the path string (44/84/86)
}

func NewBIP44KeyGenerator(mnemonic string, passphrase string) *bipKeyGenerator {
	return &bipKeyGenerator{mnemonic: mnemonic, passphrase: passphrase, purpose: bip44Purpose, pathNumber: 44}
}

func NewBIP84KeyGenerator(mnemonic string, passphrase string) *bipKeyGenerator {
	return &bipKeyGenerator{mnemonic: mnemonic, passphrase: passphrase, purpose: bip84Purpose, pathNumber: 84}
}

func NewBIP86KeyGenerator(mnemonic string, passphrase string) *bipKeyGenerator {
	return &bipKeyGenerator{mnemonic: mnemonic, passphrase: passphrase, purpose: bip86Purpose, pathNumber: 86}
}

func (g *bipKeyGenerator) CreateBIP32Key(coinType uint32, account uint32, chain uint32, addressIndex uint32) (*bip32.Key, error) {
	return utils.NewKeyFromMnemonic(g.mnemonic, g.passphrase, g.purpose, coinType, account, chain, addressIndex)
}

func (g *bipKeyGenerator) CreatePrivateKey(coinType uint32, account uint32, chain uint32, addressIndex uint32) (*ecdsa.PrivateKey, error) {
	bip32Key, err := g.CreateBIP32Key(coinType, account, chain, addressIndex)
	if err != nil {
		return nil, err
	}

	return utils.NewECDSAKeyFromBip32Key(bip32Key)
}

func (g *bipKeyGenerator) GetDerivationPath(coinType uint32, account uint32, chain uint32, addressIndex uint32) string {
	return fmt.Sprintf("m/%d'/%d'/%d'/0/%d", g.pathNumber, coinType, account, addressIndex)
}
