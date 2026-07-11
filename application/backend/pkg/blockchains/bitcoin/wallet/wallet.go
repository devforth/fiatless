package wallet

import (
	"crypto/ecdsa"
	"fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/bitcoin/client"
	bitcoin_models "fiatless/pkg/blockchains/bitcoin/models"
	"fiatless/pkg/blockchains/kernel"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/shopspring/decimal"
)

type BitcoinWallet struct {
	BaseBitcoinWallet
	client *client.Bitcoin
}

func NewBitcoinWallet(privateKey *ecdsa.PrivateKey, client *client.Bitcoin, network kernel.BitcoinNetwork, addressType address.BitcoinAddressType) *BitcoinWallet {
	//nolint:staticcheck // stdlib PrivateKey.Bytes rejects secp256k1; btcec needs raw scalar bytes.
	btcecPrivateKey, _ := btcec.PrivKeyFromBytes(privateKey.D.Bytes())
	// Assuming BaseBitcoinWallet is defined in base.go or similar in same package
	// Need to check where BaseBitcoinWallet is. It was embedded.
	return &BitcoinWallet{
		BaseBitcoinWallet: BaseBitcoinWallet{
			PrivateKey:  btcecPrivateKey,
			AddressType: addressType,
			Network:     network,
		},
		client: client,
	}
}

func (w *BitcoinWallet) GetBalance() (*bitcoin_models.BitcoinWalletBalance, error) {
	// Bitcoin client GetBalance returns decimal.Decimal
	balance, err := w.client.GetBalance(*w.GetAddress())
	if err != nil {
		return nil, err
	}
	// Wrap in model
	return &bitcoin_models.BitcoinWalletBalance{
		Balance: balance,
	}, nil
}

func (w *BitcoinWallet) Withdraw(toAddress *address.BitcoinAddress, amount decimal.Decimal, utxos []bitcoin_models.UTXO) (bitcoin_models.BitcoinWithdrawResponse, error) {
	// Bitcoin client Withdraw signature: (to *address.BitcoinAddress, amount decimal.Decimal, utxos []models.UTXO)
	// Wait, Bitcoin.Withdraw uses []bitcoin_models.UTXO? Yes, from bitcoin.go view.
	return w.client.Withdraw(toAddress, amount, utxos)
}
