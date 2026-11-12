package bitcoinoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"fiatless/internal/sqlfrag"

	"github.com/google/uuid"
)

// A point-in-time restore forgets a payout the old database sent after the point, and a Bitcoin send never expires: one
// still in a mempool would land beside the payout paid again. recovery-accept waits for this reading.

type Outpoint struct {
	TxID string
	Vout uint32
}

// The node's mempool: which transaction spends each coin there, if any.
type MempoolReader interface {
	MempoolSpenders(ctx context.Context, outpoints []Outpoint) ([]string, error)
}

// Core 24's gettxspendingprevout: one spender txid per outpoint a mempool transaction spends.
func (n *NodeRPC) MempoolSpenders(ctx context.Context, outpoints []Outpoint) ([]string, error) {
	if n == nil || n.client == nil {
		return nil, errors.New("bitcoin outbound node is not initialized")
	}
	asked := make([]map[string]any, 0, len(outpoints))
	for _, outpoint := range outpoints {
		asked = append(asked, map[string]any{"txid": strings.TrimPrefix(outpoint.TxID, "0x"), "vout": outpoint.Vout})
	}
	raw, err := n.client.Call(ctx, "gettxspendingprevout", asked)
	if err != nil {
		return nil, err
	}
	var answers []struct {
		Spender string `json:"spendingtxid"`
	}
	if err := json.Unmarshal(raw, &answers); err != nil || len(answers) != len(outpoints) {
		return nil, fmt.Errorf("bitcoin gettxspendingprevout answered %d of %d outpoints: %v",
			len(answers), len(outpoints), err)
	}
	var spenders []string
	for _, answer := range answers {
		if answer.Spender != "" {
			spenders = append(spenders, normalizeNodeTxID(answer.Spender))
		}
	}
	return spenders, nil
}

const mempoolReadingPage = 500

// Records the open recovery's reading for the network once its UTXO ingester has passed the recovery's first minutes
// and no treasury coin is spent in the node's mempool by a transaction no intent here names; returns such a
// transaction instead, which keeps the recovery open until it confirms and is decided.
func (s *Store) ReadRecoveryMempool(ctx context.Context, networkID uuid.UUID, reader MempoolReader) (string, error) {
	if s == nil || s.db == nil || ctx == nil || reader == nil {
		return "", ErrInvalidStore
	}
	db := s.db.WithContext(ctx)
	var due []struct {
		Hold     uuid.UUID `gorm:"column:hold_id"`
		Treasury string    `gorm:"column:treasury"`
	}
	// The coins of every block before the opening are in the set once the ingester is past its first minutes.
	if err := db.Raw(`
		SELECT hold.id AS hold_id, signer.main_address AS treasury
		  FROM recovery_holds AS hold
		  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = ?
		  JOIN bitcoin_utxo_ingestion_cursors AS cursor ON cursor.blockchain_id = signer.blockchain_id
		 CROSS JOIN LATERAL (
		       SELECT block.block_time FROM chain_blocks AS block
		        WHERE block.blockchain_id = cursor.blockchain_id AND block.status = 'canonical'
		          AND block.position < cursor.next_position
		        ORDER BY block.position DESC LIMIT 1) AS ingested
		 WHERE hold.accepted_at IS NULL
		   AND ingested.block_time >= hold.opened_at + interval '`+sqlfrag.RecoveryReadMargin+`'
		   AND NOT EXISTS (SELECT 1 FROM recovery_nonce_readings AS reading
		                    WHERE reading.hold_id = hold.id AND reading.blockchain_id = signer.blockchain_id)`,
		networkID).Scan(&due).Error; err != nil {
		return "", fmt.Errorf("read whether the open recovery waits for the Bitcoin mempool: %w", err)
	}
	if len(due) != 1 {
		return "", nil
	}
	for _, status := range []string{"available", "reserved"} {
		after := struct {
			amount int64
			id     uuid.UUID
		}{math.MaxInt64, uuid.Nil}
		for {
			var coins []struct {
				ID     uuid.UUID `gorm:"column:id"`
				TxID   string    `gorm:"column:txid"`
				Vout   uint32    `gorm:"column:vout"`
				Amount int64     `gorm:"column:amount_sat"`
			}
			// Keyset in idx_bitcoin_utxos_address's order: a page reads its own coins, never the ones before it.
			if err := db.Raw(`
				SELECT coin.id, coin.txid, coin.vout, coin.amount_sat FROM bitcoin_utxos AS coin
				 WHERE coin.blockchain_id = ? AND coin.address = ? AND coin.status = ?
				   AND coin.amount_sat <= ? AND (coin.amount_sat < ? OR coin.id > ?)
				 ORDER BY coin.amount_sat DESC, coin.id
				 LIMIT ?`, networkID, due[0].Treasury, status, after.amount, after.amount, after.id,
				mempoolReadingPage).Scan(&coins).Error; err != nil {
				return "", fmt.Errorf("read the treasury's coins: %w", err)
			}
			if len(coins) == 0 {
				break
			}
			outpoints := make([]Outpoint, 0, len(coins))
			for _, coin := range coins {
				outpoints = append(outpoints, Outpoint{TxID: coin.TxID, Vout: coin.Vout})
			}
			spenders, err := reader.MempoolSpenders(ctx, outpoints)
			if err != nil {
				return "", fmt.Errorf("read the node's mempool for the treasury's coins: %w", err)
			}
			if len(spenders) > 0 {
				var unknown []string
				if err := db.Raw(`
					SELECT spender FROM unnest(?::text[]) AS spender
					 WHERE NOT EXISTS (SELECT 1 FROM bitcoin_transaction_intents AS intent
					                    WHERE intent.blockchain_id = ? AND intent.txid = spender)
					   AND NOT EXISTS (SELECT 1 FROM bitcoin_sweep_intents AS intent
					                    WHERE intent.blockchain_id = ? AND intent.txid = spender)
					 LIMIT 1`, sqlfrag.TextArray(spenders), networkID, networkID).Scan(&unknown).Error; err != nil {
					return "", fmt.Errorf("match the mempool's spenders to our intents: %w", err)
				}
				if len(unknown) == 1 {
					return unknown[0], nil
				}
			}
			last := coins[len(coins)-1]
			after.amount, after.id = last.Amount, last.ID
		}
	}
	if err := db.Exec(`
		INSERT INTO recovery_nonce_readings (hold_id, blockchain_id) VALUES (?, ?)
		ON CONFLICT (hold_id, blockchain_id) DO NOTHING`, due[0].Hold, networkID).Error; err != nil {
		return "", fmt.Errorf("record the Bitcoin mempool reading for the open recovery: %w", err)
	}
	return "", nil
}
