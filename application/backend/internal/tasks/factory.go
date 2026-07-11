package tasks

import (
	"context"
	"time"

	"github.com/google/uuid"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	bitcoinTasks "fiatless/internal/tasks/bitcoin"
	ethereumTasks "fiatless/internal/tasks/ethereum"
	solanaTasks "fiatless/internal/tasks/solana"
	tronTasks "fiatless/internal/tasks/tron"
	"fiatless/internal/wallets/bitcoin"
	"fiatless/internal/wallets/solana"
	"fiatless/internal/wallets/tron"
	"fiatless/internal/walletsync"
	eth_address "fiatless/pkg/blockchains/ethereum/utils/address"
	eth_wallet "fiatless/pkg/blockchains/ethereum/utils/wallet"
	tron_address "fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/blockchains/tron/wallet"
	"fiatless/pkg/registry"
)

type TaskFactory struct {
}

func NewTaskFactory() *TaskFactory {
	return &TaskFactory{}
}

func (f *TaskFactory) CreateBitcoinBlocksTask(blockchainID uuid.UUID, timeout, cycleDelay time.Duration, walletManager *bitcoin.WalletManager, repositories *repositories.Repositories) Task {
	blocksTask := bitcoinTasks.NewBlocksTask(blockchainID, walletManager, repositories)

	return Task{
		Name:       "BitcoinBlocks",
		Timeout:    timeout,
		CycleDelay: &cycleDelay,
		Do:         blocksTask.Do,
	}
}

func (f *TaskFactory) CreateSolanaBlocksTask(blockchainID uuid.UUID, timeout, cycleDelay time.Duration, walletManager *solana.WalletManager, repositories *repositories.Repositories) Task {
	blocksTask := solanaTasks.NewBlocksTask(blockchainID, walletManager, repositories)

	return Task{
		Name:       "SolanaBlocks",
		Timeout:    timeout,
		CycleDelay: &cycleDelay,
		Do:         blocksTask.Do,
	}
}

func (f *TaskFactory) CreateSolanaTransactionsTask(blockchainID uuid.UUID, timeout, cycleDelay time.Duration, walletManager *solana.WalletManager, repositories *repositories.Repositories) Task {
	transactionsTask := solanaTasks.NewTransactionsTask(blockchainID, walletManager, repositories)

	return Task{
		Name:       "SolanaTransactions",
		Timeout:    timeout,
		CycleDelay: &cycleDelay,
		Do:         transactionsTask.Do,
	}
}

func (f *TaskFactory) CreateEVMBlocksTask(blockchainID uuid.UUID, timeout, cycleDelay time.Duration, walletManager registry.EVMWalletManager, repositories *repositories.Repositories) Task {
	blocksTask := ethereumTasks.NewBlocksTask(blockchainID, walletManager, repositories)

	return Task{
		Name:       "EVMBlocks-" + blockchainID.String(),
		Timeout:    timeout,
		CycleDelay: &cycleDelay,
		Do:         blocksTask.Do,
	}
}

func (f *TaskFactory) CreateEVMSweepingTask(sweepingSession *models.SweepingSession, wallets []*eth_wallet.EthereumWallet, mainWallet *eth_wallet.EthereumWallet, targetAddress *eth_address.EthereumAddress, timeout time.Duration, repositories *repositories.Repositories) Task {
	sweepingTask := ethereumTasks.NewSweepingTask(sweepingSession, wallets, mainWallet, targetAddress, repositories)

	return Task{
		Name:       "EVMSweeping-" + sweepingSession.ID.String(),
		Timeout:    timeout,
		CycleDelay: nil,
		Do:         sweepingTask.Do,
	}
}

func (f *TaskFactory) CreateTronBlocksTask(blockchainID uuid.UUID, timeout, cycleDelay time.Duration, walletManager *tron.WalletManager, repositories *repositories.Repositories) Task {
	blocksTask := tronTasks.NewBlocksTask(blockchainID, walletManager, repositories)

	return Task{
		Name:       "TronBlocks",
		Timeout:    timeout,
		CycleDelay: &cycleDelay,
		Do:         blocksTask.Do,
	}
}

// CreateWalletSyncTask is the recurring wallet history sync for one source
// (one blockchain): every cycle it re-enumerates wallets/tokens and advances
// each stream by one window.
func (f *TaskFactory) CreateWalletSyncTask(source walletsync.Source, engine *walletsync.Engine, timeout, cycleDelay time.Duration) Task {
	return Task{
		Name:       "WalletSync-" + source.BlockchainID().String(),
		Timeout:    timeout,
		CycleDelay: &cycleDelay,
		Do: func(ctx context.Context) error {
			return engine.RunOnce(ctx, source)
		},
	}
}

// CreateWalletBackfillTask is the one-time history download for a freshly
// created wallet (CycleDelay nil schedules it immediately, once). Its failure
// is not fatal: the recurring sync task picks the wallet up on its next cycle.
func (f *TaskFactory) CreateWalletBackfillTask(source walletsync.Source, engine *walletsync.Engine, walletAddress string, timeout time.Duration) Task {
	return Task{
		// Unique per wallet so concurrent creations don't share a name.
		Name:       "WalletBackfill-" + source.BlockchainID().String() + "-" + walletAddress,
		Timeout:    timeout,
		CycleDelay: nil,
		Do: func(ctx context.Context) error {
			return engine.BackfillWallet(ctx, source, walletAddress)
		},
	}
}

func (f *TaskFactory) CreateTronSweepingTask(sweepingSession *models.SweepingSession, wallets []*wallet.TronWallet, mainWallet wallet.TronWallet, trxHolderWallet wallet.TronWallet, targetAddress *tron_address.TronAddress, timeout time.Duration, repositories *repositories.Repositories, trxTokenID uuid.UUID) Task {
	sweepingTask := tronTasks.NewSweepingTask(sweepingSession, wallets, mainWallet, trxHolderWallet, targetAddress, repositories, trxTokenID)

	return Task{
		// Unique per session: concurrent sweeping sessions must not share a
		// taskControls key, otherwise one would overwrite/stop the other.
		Name:       "TronSweeping-" + sweepingSession.ID.String(),
		Timeout:    timeout,
		CycleDelay: nil,
		Do:         sweepingTask.Do,
	}
}
