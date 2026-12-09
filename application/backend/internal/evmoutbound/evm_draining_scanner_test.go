package evmoutbound_test

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// erc20 transfer(address,uint256)
var drainTransferSelector = []byte{0xa9, 0x05, 0x9c, 0xbb}

// A scanner draining a 0.45 s chain: each period it holds the checkpoint for most of the period and commits a
// step one block behind the node, then catches up in a short second step.
type drainingScanner struct {
	db           *gorm.DB
	world        *drainWorld
	blockchainID uuid.UUID
	checkpointID uuid.UUID
	revision     int64
	decoder      *chainevm.Decoder
	writer       *canonical.Writer
	lock         string
	period       time.Duration
	hold         time.Duration

	mu       sync.Mutex
	steps    int
	lagged   int
	waits    int
	waiters  map[string]int
	failures []error
	stop     chan struct{}
	done     chan struct{}
}

func (s *drainingScanner) start() {
	s.stop, s.done = make(chan struct{}), make(chan struct{})
	watched := make(chan struct{})
	go s.watchWaits(watched)
	go func() {
		defer close(s.done)
		defer func() { <-watched }()
		for {
			select {
			case <-s.stop:
				return
			default:
			}
			began := time.Now()
			// Mid-drain: the node already holds the next block.
			s.step(s.hold, 1)
			s.step(time.Millisecond, 0)
			if rest := s.period - time.Since(began); rest > 0 {
				select {
				case <-s.stop:
					return
				case <-time.After(rest):
				}
			}
		}
	}()
}

func (s *drainingScanner) halt() {
	if s.stop == nil {
		return
	}
	close(s.stop)
	<-s.done
	s.stop = nil
}

func (s *drainingScanner) record(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures = append(s.failures, err)
}

func (s *drainingScanner) counts() (steps, lagged int, failures []error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.steps, s.lagged, append([]error(nil), s.failures...)
}

// Samples, until stopped, how often any session in this database waited on the checkpoint's row lock.
func (s *drainingScanner) watchWaits(watched chan<- struct{}) {
	defer close(watched)
	for {
		select {
		case <-s.stop:
			return
		case <-time.After(2 * time.Millisecond):
		}
		var waiting []string
		if err := s.db.Raw(`
			SELECT left(regexp_replace(activity.query, '\s+', ' ', 'g'), 140) FROM pg_locks AS lock
			  JOIN pg_stat_activity AS activity ON activity.pid = lock.pid
			 WHERE lock.locktype = 'tuple' AND lock.relation = 'chain_sync_checkpoints'::regclass
			   AND lock.database = (SELECT oid FROM pg_database WHERE datname = current_database())
			   AND activity.wait_event_type = 'Lock'`).Scan(&waiting).Error; err != nil {
			s.record(fmt.Errorf("sample checkpoint lock waits: %w", err))
			return
		}
		if len(waiting) > 0 {
			s.mu.Lock()
			s.waits++
			if s.waiters == nil {
				s.waiters = map[string]int{}
			}
			for _, query := range waiting {
				s.waiters[query]++
			}
			s.mu.Unlock()
		}
	}
}

func (s *drainingScanner) waited() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waits
}

// The statements seen waiting on the checkpoint's row lock, with how many samples caught each.
func (s *drainingScanner) waitingStatements() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	lines := make([]string, 0, len(s.waiters))
	for query, samples := range s.waiters {
		lines = append(lines, fmt.Sprintf("%5d  %s", samples, query))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func (s *drainingScanner) step(hold time.Duration, lag int64) {
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var next int64
		if err := tx.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE id = ? `+s.lock,
			s.checkpointID).Scan(&next).Error; err != nil {
			return fmt.Errorf("lock the checkpoint: %w", err)
		}
		s.world.advanceHead(next + lag)
		block, err := insertDrainBlock(tx, s.world, s.blockchainID, next)
		if err != nil {
			return err
		}
		if err := s.include(tx, block); err != nil {
			return err
		}
		time.Sleep(hold)
		observed := s.world.Header(next + lag)
		result := tx.Exec(`
			UPDATE chain_sync_checkpoints
			   SET next_position = ?, last_block_id = ?, last_block_hash = ?, version = version + 1,
			       observed_position = ?, observed_hash = ?, node_heads_observed_at = clock_timestamp(),
			       last_successful_scan_at = clock_timestamp(), scanner_stale = false, scanner_lag = ?,
			       halted_at = NULL, halt_reason = NULL, last_error = NULL, updated_at = clock_timestamp()
			 WHERE id = ?`,
			next+1, block.ID, *block.BlockHash, next+lag, strings.ToLower(observed.Hash().Hex()), lag,
			s.checkpointID)
		if result.Error != nil || result.RowsAffected != 1 {
			return fmt.Errorf("advance the checkpoint: rows=%d err=%v", result.RowsAffected, result.Error)
		}
		return nil
	})
	s.mu.Lock()
	s.steps++
	if lag > 0 {
		s.lagged++
	}
	s.mu.Unlock()
	if err != nil {
		s.record(err)
	}
}

func insertDrainBlock(tx *gorm.DB, world *drainWorld, blockchainID uuid.UUID, position int64) (models.ChainBlock, error) {
	header := world.Header(position)
	hash, parent := strings.ToLower(header.Hash().Hex()), strings.ToLower(header.ParentHash.Hex())
	blockTime := time.Unix(int64(header.Time), 0).UTC()
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: blockchainID, Position: position,
		BlockHash: &hash, ParentHash: &parent, BlockTime: &blockTime,
		Status:   models.ChainBlockStatusCanonical,
		Metadata: datatypes.JSON([]byte(`{"stream":"live:evm:canonical:v1"}`)),
	}
	if err := tx.Omit(clause.Associations).Create(&block).Error; err != nil {
		return models.ChainBlock{}, fmt.Errorf("insert block %d: %w", position, err)
	}
	return block, nil
}

// The block's transactions go through the production decoder and canonical writer, inside the scanner's step.
func (s *drainingScanner) include(tx *gorm.DB, block models.ChainBlock) error {
	sends := s.world.takeBlock(block.Position)
	if len(sends) == 0 {
		return nil
	}
	transactions := make([]canonical.Transaction, 0, len(sends))
	logIndex := uint64(0)
	for index, send := range sends {
		observation, err := s.world.land(block.Position, send, uint64(index), &logIndex)
		if err != nil {
			return err
		}
		observation.BlockHash, observation.BlockNumber = *block.BlockHash, uint64(block.Position)
		decoded, err := s.decoder.Decode(observation)
		if err != nil {
			return fmt.Errorf("decode %s: %w", observation.TxHash, err)
		}
		eventTime := time.Unix(int64(s.world.Header(block.Position).Time), 0).UTC()
		transaction, err := scan.CanonicalTransaction(decoded, &block.ID, &eventTime, "drain:block:"+*block.BlockHash)
		if err != nil {
			return err
		}
		transactions = append(transactions, transaction)
	}
	_, err := s.writer.WriteTx(context.Background(), tx, canonical.Batch{
		BlockchainID: s.blockchainID, AllowlistRevision: s.revision,
		Source: models.ChainEventSourceNode, Provider: "drain",
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
		ObservedAt:      time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(fmt.Sprintf(`{"block_position":%d}`, block.Position)),
		Transactions:    transactions,
	})
	if err != nil {
		return fmt.Errorf("write block %d: %w", block.Position, err)
	}
	return nil
}

// Applies the send to the world's balances and describes it as the node's receipt would.
func (w *drainWorld) land(
	position int64, send *types.Transaction, index uint64, logIndex *uint64,
) (chainevm.Observation, error) {
	sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(drainChainID)), send)
	if err != nil || send.To() == nil {
		return chainevm.Observation{}, fmt.Errorf("an unsendable transaction reached the block: %v", err)
	}
	from, to := drainAddress(sender.Hex()), drainAddress(send.To().Hex())
	fee := new(big.Int).Mul(new(big.Int).SetUint64(send.Gas()), send.GasFeeCap())
	if price := big.NewInt(drainGasPrice); send.GasFeeCap().Cmp(price) > 0 {
		fee = new(big.Int).Mul(new(big.Int).SetUint64(send.Gas()), price)
	}
	observation := chainevm.Observation{
		TxHash: strings.ToLower(send.Hash().Hex()), TransactionIndex: index,
		From: from, To: &to, ValueAtomic: send.Value().String(), FeeAtomic: fee.String(),
		Input: hexutil.Encode(send.Data()), Succeeded: true,
	}
	w.credit(position, from, false, new(big.Int).Neg(new(big.Int).Add(send.Value(), fee)))
	data := send.Data()
	if to == drainTokenContract && len(data) == 68 && bytes.Equal(data[:4], drainTransferSelector) {
		recipient := drainAddress(common.BytesToAddress(data[16:36]).Hex())
		amount := new(big.Int).SetBytes(data[36:68])
		w.credit(position, from, true, new(big.Int).Neg(amount))
		w.credit(position, recipient, true, amount)
		observation.Logs = []chainevm.LogObservation{{
			ContractAddress: drainTokenContract, LogIndex: *logIndex,
			Topics: []string{
				chainevm.ERC20TransferTopic, testutil.EVMAddressTopic(from), testutil.EVMAddressTopic(recipient),
			},
			Data: erc20SweepUint256(amount),
		}}
		*logIndex++
		return observation, nil
	}
	if len(data) > 0 {
		return chainevm.Observation{}, fmt.Errorf("the drain world only carries plain and token transfers")
	}
	w.credit(position, to, false, send.Value())
	return observation, nil
}
