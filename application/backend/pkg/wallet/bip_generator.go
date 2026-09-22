package wallet

import (
	"crypto/ecdsa"
	"fmt"

	"fiatless/pkg/utils"

	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
)

const (
	bip44Purpose uint32 = 0x8000002C
	bip49Purpose uint32 = 0x80000031
	bip84Purpose uint32 = 0x80000054
	bip86Purpose uint32 = 0x80000056
)

type BIPKeyGenerator struct {
	mnemonic   string
	passphrase string
	purpose    uint32 // hardened, for derivation
	pathNumber uint32 // unhardened, for the path string (44/49/84/86)
}

func NewBIP44KeyGenerator(mnemonic string, passphrase string) *BIPKeyGenerator {
	return &BIPKeyGenerator{mnemonic: mnemonic, passphrase: passphrase, purpose: bip44Purpose, pathNumber: 44}
}

// Not interchangeable with BIP-84: the same index gives a different key, which a standard wallet would not reconstruct.
func NewBIP49KeyGenerator(mnemonic string, passphrase string) *BIPKeyGenerator {
	return &BIPKeyGenerator{mnemonic: mnemonic, passphrase: passphrase, purpose: bip49Purpose, pathNumber: 49}
}

func NewBIP84KeyGenerator(mnemonic string, passphrase string) *BIPKeyGenerator {
	return &BIPKeyGenerator{mnemonic: mnemonic, passphrase: passphrase, purpose: bip84Purpose, pathNumber: 84}
}

func NewBIP86KeyGenerator(mnemonic string, passphrase string) *BIPKeyGenerator {
	return &BIPKeyGenerator{mnemonic: mnemonic, passphrase: passphrase, purpose: bip86Purpose, pathNumber: 86}
}

func (g *BIPKeyGenerator) CreateBIP32Key(coinType uint32, account uint32, chain uint32, addressIndex uint32) (*hdkeychain.ExtendedKey, error) {
	return utils.NewKeyFromMnemonic(g.mnemonic, g.passphrase, g.purpose, coinType, account, chain, addressIndex)
}

func (g *BIPKeyGenerator) CreatePrivateKey(coinType uint32, account uint32, chain uint32, addressIndex uint32) (*ecdsa.PrivateKey, error) {
	bip32Key, err := g.CreateBIP32Key(coinType, account, chain, addressIndex)
	if err != nil {
		return nil, err
	}

	return utils.NewECDSAKeyFromBip32Key(bip32Key)
}

// Must describe exactly what CreateBIP32Key derives: the string goes into immutable chain_signer_bindings.
func (g *BIPKeyGenerator) GetDerivationPath(coinType uint32, account uint32, chain uint32, addressIndex uint32) string {
	return fmt.Sprintf("m/%d'/%d'/%d'/%d/%d", g.pathNumber, coinType, account, chain, addressIndex)
}
