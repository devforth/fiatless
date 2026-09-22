package utils

import (
	"crypto/ecdsa"

	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/ethereum/go-ethereum/crypto"
	bip39 "github.com/tyler-smith/go-bip39"
)

// purpose arrives already hardened; coin and account are hardened here.
func NewKeyFromMasterKey(masterKey *hdkeychain.ExtendedKey, purpose uint32, coin uint32, account uint32, chain uint32, address_index uint32) (*hdkeychain.ExtendedKey, error) {
	child := masterKey
	for _, index := range []uint32{purpose, hdkeychain.HardenedKeyStart + coin, hdkeychain.HardenedKeyStart + account, chain, address_index} {
		var err error
		if child, err = child.Derive(index); err != nil {
			return nil, err
		}
	}
	return child, nil
}

func NewKeyFromMnemonic(mnemonic string, passphrase string, purpose uint32, coin uint32, account uint32, chain uint32, address_index uint32) (*hdkeychain.ExtendedKey, error) {
	seed, err := bip39.NewSeedWithErrorChecking(mnemonic, passphrase)
	if err != nil {
		return nil, err
	}

	// The network only stamps xprv/xpub version bytes, which nothing reads; derivation is network-independent.
	masterKey, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	if err != nil {
		return nil, err
	}

	return NewKeyFromMasterKey(masterKey, purpose, coin, account, chain, address_index)
}

// On go-ethereum's curve, so downstream signing and address derivation see one key type.
func NewECDSAKeyFromBip32Key(key *hdkeychain.ExtendedKey) (*ecdsa.PrivateKey, error) {
	priv, err := key.ECPrivKey()
	if err != nil {
		return nil, err
	}
	return crypto.ToECDSA(priv.Serialize())
}
