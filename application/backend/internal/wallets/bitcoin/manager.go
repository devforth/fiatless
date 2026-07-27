package bitcoin

import (
	"context"

	"fiatless/internal/constants"
	"fiatless/internal/repositories"
	"fiatless/internal/wallets/core"
	"fiatless/pkg/blockchains/bitcoin/address"
	"fiatless/pkg/blockchains/bitcoin/client"
	bitcoin_models "fiatless/pkg/blockchains/bitcoin/models"
	"fiatless/pkg/blockchains/bitcoin/wallet"
	"fiatless/pkg/blockchains/kernel"
	"fiatless/pkg/utils"
	wallet_types "fiatless/pkg/wallet"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/shopspring/decimal"
)

// WalletManager is the Bitcoin wallet manager. The generic core.Manager (embedded)
// provides wallet/address/index behavior; this type adds the Bitcoin-specific
// surface: the RPC client (used by the block-scan task) and the UTXO-based
// Withdraw.
type WalletManager struct {
	*core.Manager[*wallet.BitcoinWallet, address.BitcoinAddress]
	Client       *client.Bitcoin
	repositories *repositories.Repositories
	network      kernel.BitcoinNetwork
}

// NewWalletManager creates a new Bitcoin wallet manager.
func NewWalletManager(keyGenerator wallet_types.KeyGenerator, client *client.Bitcoin, repositories *repositories.Repositories, network kernel.BitcoinNetwork, addressType address.BitcoinAddressType) *WalletManager {
	return &WalletManager{
		Manager: core.New(core.Driver[*wallet.BitcoinWallet, address.BitcoinAddress]{
			Repos:          repositories,
			BlockchainID:   constants.GetBitcoinBlockchainID(network),
			DerivationPath: func(index uint32) string { return keyGenerator.GetDerivationPath(utils.BitcoinCoinType, 0, 0, index) },
			Derive: func(index uint32) (*wallet.BitcoinWallet, error) {
				priv, err := keyGenerator.CreatePrivateKey(utils.BitcoinCoinType, 0, 0, index)
				if err != nil {
					return nil, err
				}
				return wallet.NewBitcoinWallet(priv, client, network, addressType), nil
			},
			AddressOf: func(w *wallet.BitcoinWallet) string { return w.GetAddress().String() },
			ParseAddress: func(s string) (address.BitcoinAddress, error) {
				a, err := address.NewBitcoinAddressFromString(s, network)
				if err != nil {
					return address.BitcoinAddress{}, err
				}
				return *a, nil
			},
		}),
		Client:       client,
		repositories: repositories,
		network:      network,
	}
}

// Withdraw spends the wallet's UTXOs to the destination. It is Bitcoin-specific
// (UTXO model) so it lives here rather than in the generic core.
func (m *WalletManager) Withdraw(to *address.BitcoinAddress, amount decimal.Decimal) (bitcoin_models.BitcoinWithdrawResponse, error) {
	addresses, err := m.GetAllAddresses()
	if err != nil {
		return bitcoin_models.BitcoinWithdrawResponse{}, err
	}
	var addressesStrings []string
	for _, a := range addresses {
		addressesStrings = append(addressesStrings, a.String())
	}
	utxos, err := m.repositories.UTXO.GetUTXOsByWalletAddresses(context.Background(), addressesStrings)
	if err != nil {
		return bitcoin_models.BitcoinWithdrawResponse{}, err
	}
	var utxosBp []bitcoin_models.UTXO
	for _, utxo := range utxos {
		utxoAddress, err := address.NewBitcoinAddressFromString(utxo.Address, m.network)
		if err != nil {
			return bitcoin_models.BitcoinWithdrawResponse{}, err
		}
		w, err := m.GetWallet(utxoAddress.String())
		if err != nil {
			return bitcoin_models.BitcoinWithdrawResponse{}, err
		}
		privBytes := w.GetPrivateKey().Key.Bytes()
		privBase58 := base58.Encode(privBytes[:])
		utxosBp = append(utxosBp, bitcoin_models.UTXO{
			TransactionID:     utxo.Transaction.TxID,
			Vout:              utxo.Vout,
			PrivateKey:        privBase58,
			Amount:            utxo.Amount,
			ScriptPubKeyBytes: utxo.ScriptPubKeyBytes,
		})
	}
	return m.Client.Withdraw(to, amount, utxosBp)
}
