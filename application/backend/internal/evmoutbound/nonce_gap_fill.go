package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"fiatless/internal/applog"
	"fiatless/internal/models"
	"fiatless/internal/outbound"
	"fiatless/internal/sqlfrag"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
)

// Why a requested fill was never signed: the nonce was not the empty one at the scanner's latest block.
const (
	gapNonceTakenCode      = "nonce_already_taken"
	gapNonceLowerEmptyCode = "lower_nonce_empty"
)

const (
	selfTransferGasLimit  = 21_000
	selfTransferFeePolicy = models.WithdrawalFeePolicyFast
	nonceGapFillBatch     = 16
	nonceGapFillRequested = "requested"
	nonceGapFillSigned    = "signed"
	nonceGapFillFilled    = "filled"
	nonceGapFillRefused   = "refused"
)

// An operator's fill, the scanner's newest canonical block, where the nonce is read, and the block below the followed
// reorg depth, where a taken nonce stays taken.
type nonceGapFill struct {
	ID           uuid.UUID `gorm:"column:id"`
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	Address      string    `gorm:"column:address"`
	Nonce        string    `gorm:"column:nonce"`
	Status       string    `gorm:"column:status"`
	TxHash       *string   `gorm:"column:tx_hash"`
	WireBytes    []byte    `gorm:"column:signed_transaction_bytes"`
	ChainID      string    `gorm:"column:chain_id"`
	AnchorHash   string    `gorm:"column:anchor_hash"`
	ProofHash    *string   `gorm:"column:proof_hash"`
}

func (s *Store) openNonceGapFills(ctx context.Context, networkIDs []uuid.UUID, reorgDepth uint64) ([]nonceGapFill, error) {
	allowed, err := normalizeReconciliationNetworkAllowlist(networkIDs)
	if err != nil {
		return nil, err
	}
	var fills []nonceGapFill
	if err := s.db.WithContext(ctx).Raw(`
		SELECT fill.id, fill.blockchain_id, fill.address, fill.nonce::text AS nonce, fill.status, fill.tx_hash,
		       fill.signed_transaction_bytes, runtime.reference AS chain_id, checkpoint.last_block_hash AS anchor_hash,
		       proof_block.block_hash AS proof_hash
		  FROM evm_nonce_gap_fills AS fill
		  JOIN chain_runtime_identities AS runtime
		    ON runtime.blockchain_id = fill.blockchain_id AND runtime.namespace = 'eip155'
		  JOIN chain_sync_checkpoints AS checkpoint
		    ON checkpoint.blockchain_id = fill.blockchain_id
		   AND checkpoint.stream = 'live:evm:canonical:v1'
		   AND `+sqlfrag.HealthyCheckpoint+`
		  LEFT JOIN chain_blocks AS proof_block
		    ON proof_block.blockchain_id = fill.blockchain_id AND proof_block.status = 'canonical'
		   AND proof_block.position = evm_nonce_proof_position(fill.blockchain_id, ?::bigint)
		 WHERE fill.blockchain_id IN ? AND fill.status IN (?, ?)
		 ORDER BY fill.created_at, fill.id
		 LIMIT ?`, int64(reorgDepth), allowed, nonceGapFillRequested, nonceGapFillSigned,
		nonceGapFillBatch).Scan(&fills).Error; err != nil {
		return nil, fmt.Errorf("find the requested EVM nonce gap fills: %w", err)
	}
	return fills, nil
}

func (s *Store) refuseNonceGapFill(ctx context.Context, fill nonceGapFill, code string) error {
	return s.moveNonceGapFill(ctx, fill, nonceGapFillRefused, `refusal_code = ?,`, code)
}

func (s *Store) finishNonceGapFill(ctx context.Context, fill nonceGapFill) error {
	return s.moveNonceGapFill(ctx, fill, nonceGapFillFilled, ``)
}

// The schema refuses bytes at a nonce the gateway signed or not below the waiting payout's; nothing is sent then.
func (s *Store) recordNonceGapFill(ctx context.Context, fill nonceGapFill, signed SignedTransaction) error {
	return s.moveNonceGapFill(ctx, fill, nonceGapFillSigned,
		`tx_hash = ?, signed_transaction_bytes = ?, signed_at = clock_timestamp(),`,
		signed.TxHash(), signed.WireBytes())
}

func (s *Store) moveNonceGapFill(ctx context.Context, fill nonceGapFill, status, set string, args ...any) error {
	result := s.db.WithContext(ctx).Exec(`
		UPDATE evm_nonce_gap_fills SET status = ?, `+set+` updated_at = clock_timestamp()
		 WHERE id = ? AND status = ?`, append(append([]any{status}, args...), fill.ID, fill.Status)...)
	if result.Error != nil {
		return fmt.Errorf("move the EVM nonce gap fill to %s: %w", status, result.Error)
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("the EVM nonce gap fill %s moved meanwhile", fill.ID)
	}
	return nil
}

// An operator asked for these: each fill is signed only while its nonce is the empty one at the scanner's newest
// canonical block, is sent byte for byte while that block shows the nonce empty, and ends once the nonce is taken
// below the followed reorg depth, since a reorg can empty it again above that.
func (w *Worker) fillNonceGaps(ctx context.Context) error {
	fills, err := w.store.openNonceGapFills(ctx, w.networkIDs, w.reorgDepth)
	if err != nil {
		return err
	}
	return outbound.EachNetwork(fills,
		func(fill nonceGapFill) uuid.UUID { return fill.BlockchainID },
		func(fill nonceGapFill) error {
			network, ok := w.networks[fill.BlockchainID]
			if !ok {
				return nil
			}
			return w.fillNonceGap(ctx, network, fill)
		})
}

func (w *Worker) fillNonceGap(ctx context.Context, network Network, fill nonceGapFill) error {
	nonce, err := strconv.ParseUint(fill.Nonce, 10, 64)
	if err != nil || !canonicalLowerAddress(fill.Address) || !common.IsHexHash(fill.AnchorHash) {
		return nil
	}
	treasury := common.HexToAddress(fill.Address)
	readContext, cancelRead := context.WithTimeout(ctx, w.observationTimeout)
	defer cancelRead()
	account, err := NonceAtCanonicalBlock(readContext, network.Node, treasury, common.HexToHash(fill.AnchorHash))
	if err != nil {
		return &nodeRequestError{"read the EVM treasury nonce at the scanner's block", err}
	}
	if fill.Status == nonceGapFillSigned {
		if fill.ProofHash != nil && common.IsHexHash(*fill.ProofHash) {
			deep, err := NonceAtCanonicalBlock(readContext, network.Node, treasury, common.HexToHash(*fill.ProofHash))
			if err != nil {
				return &nodeRequestError{"read the EVM treasury nonce below the reorg depth", err}
			}
			if deep > nonce {
				return w.store.finishNonceGapFill(ctx, fill)
			}
		}
		if account > nonce {
			return nil
		}
		return w.sendNonceGapFill(ctx, network, fill)
	}
	switch {
	case account > nonce:
		return w.store.refuseNonceGapFill(ctx, fill, gapNonceTakenCode)
	case account < nonce:
		return w.store.refuseNonceGapFill(ctx, fill, gapNonceLowerEmptyCode)
	}
	signed, err := w.signNonceGapFill(readContext, network, fill, nonce)
	if err != nil {
		return err
	}
	if err := w.store.recordNonceGapFill(ctx, fill, signed); err != nil {
		return err
	}
	hash := signed.TxHash()
	fill.Status, fill.TxHash, fill.WireBytes = nonceGapFillSigned, &hash, signed.WireBytes()
	return w.sendNonceGapFill(ctx, network, fill)
}

func (w *Worker) signNonceGapFill(
	ctx context.Context, network Network, fill nonceGapFill, nonce uint64,
) (SignedTransaction, error) {
	chainID, ok := new(big.Int).SetString(fill.ChainID, 10)
	if !ok {
		return SignedTransaction{}, errors.New("invalid EVM chain ID for a nonce gap fill")
	}
	header, err := network.Node.HeaderByNumber(ctx, nil)
	if err != nil || header == nil {
		return SignedTransaction{}, &nodeRequestError{"read the EVM head for a nonce gap fill", err}
	}
	fee, err := PriceTransferFee(ctx, network.Node, network.Policy, selfTransferFeePolicy, selfTransferGasLimit, header)
	if err != nil {
		return SignedTransaction{}, fmt.Errorf("price the EVM nonce gap fill: %w", err)
	}
	request := Request{ChainID: chainID, Nonce: nonce, GasLimit: fee.GasLimit}
	if fee.LegacyGasPrice != nil {
		request.LegacyFee = &LegacyFee{GasPrice: fee.LegacyGasPrice}
	} else {
		request.EIP1559Fee = &EIP1559Fee{MaxPriorityFeePerGas: fee.MaxPriorityFeePerGas, MaxFeePerGas: fee.MaxFeePerGas}
	}
	signed, err := BuildSelfTransfer(network.Signer, request)
	if err != nil || signed.ProtocolIdentity().From != fill.Address {
		return SignedTransaction{}, ErrSigningFailed
	}
	return signed, nil
}

// The exact bytes again while a node does not hold them; a refusal is the node's answer about these bytes alone.
func (w *Worker) sendNonceGapFill(ctx context.Context, network Network, fill nonceGapFill) error {
	if fill.TxHash == nil {
		return nil
	}
	sendContext, cancel := context.WithTimeout(ctx, w.broadcastTimeout)
	defer cancel()
	var signed types.Transaction
	if err := signed.UnmarshalBinary(fill.WireBytes); err != nil || strings.ToLower(signed.Hash().Hex()) != *fill.TxHash {
		return nil
	}
	if _, _, err := network.Node.TransactionByHash(sendContext, signed.Hash()); err == nil {
		return nil
	} else if !errors.Is(err, ethereum.NotFound) {
		return &nodeRequestError{"look up an EVM nonce gap fill", err}
	}
	hash, err := network.Node.SendRawTransaction(sendContext, fill.WireBytes)
	var refusal gethrpc.Error
	if errors.As(err, &refusal) {
		applog.L().Warn("the node refused an EVM nonce gap fill", "fill_id", fill.ID, "tx_hash", *fill.TxHash,
			"code", refusal.ErrorCode(), "reason", refusal.Error())
		return nil
	}
	if err != nil {
		return &nodeRequestError{"send an EVM nonce gap fill", err}
	}
	if strings.ToLower(hash.Hex()) != *fill.TxHash {
		return errors.New("the node acknowledged an EVM nonce gap fill under another hash")
	}
	return nil
}
