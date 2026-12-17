package bitcoinoutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"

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
		asked = append(asked, map[string]any{"txid": outpoint.TxID, "vout": outpoint.Vout})
	}
	raw, err := n.client.Call(ctx, "gettxspendingprevout", asked)
	if err != nil {
		return nil, err
	}
	var answers []struct {
		TxID    string  `json:"txid"`
		Vout    *uint32 `json:"vout"`
		Spender string  `json:"spendingtxid"`
	}
	if err := json.Unmarshal(raw, &answers); err != nil || len(answers) != len(outpoints) {
		return nil, fmt.Errorf("bitcoin gettxspendingprevout answered %d of %d outpoints: %v",
			len(answers), len(outpoints), err)
	}
	var spenders []string
	for index, answer := range answers {
		// Core answers each outpoint where it was asked: one repeated or left out would read as unspent.
		if asked := outpoints[index]; answer.Vout == nil || *answer.Vout != asked.Vout ||
			!strings.EqualFold(answer.TxID, asked.TxID) {
			return nil, fmt.Errorf("bitcoin gettxspendingprevout answered for another outpoint than %s:%d at %d",
				asked.TxID, asked.Vout, index)
		}
		if answer.Spender != "" {
			spenders = append(spenders, normalizeNodeTxID(answer.Spender))
		}
	}
	return spenders, nil
}

var mempoolReadingPage = 500

// A cycle's share for the reading: a slow node or a treasury of dust must not starve the rest of the lane's cycle.
var mempoolReadingBudget = LeaseDuration / 4

// Reserved first: during a hold a coin only goes back from reserved to available, so a resumed reading passes none by.
var mempoolReadingStatuses = []string{"reserved", "available"}

// Where a reading cut short resumes: past the clean pages it read for the hold, over the treasury walk it began on. A
// restart reads from the first coin.
type MempoolPosition struct {
	hold   uuid.UUID
	walked int64
	status int
	amount int64
	id     uuid.UUID
	// Outpoints a call, halved when a cycle's first call alone outlasts the reading's share.
	page int
	// Coins read so far, for the log.
	read int
}

func (p *MempoolPosition) pageSize() int {
	if p == nil || p.page <= 0 {
		return mempoolReadingPage
	}
	return p.page
}

// The open recovery's unrecorded reading on the network once its scanner has read past the recovery's first minutes and
// its UTXO ingester holds every tracked transaction up to the last block mined before then (on a quiet network, none,
// so its cursor need not move): the treasury, the completion of the treasury walk its coins reflect, and whether its
// history still owes coins. Each state's first transaction past the cursor is one entry of its position index, so no
// statistics make the rule read a network's transactions.
const recoveryReadingState = `
	SELECT hold.id AS hold_id, signer.blockchain_id, signer.main_address AS treasury,
	       COALESCE((SELECT (extract(epoch FROM meta.history_sync_completed_at) * 1000000)::bigint
	                   FROM wallet_meta AS meta WHERE meta.blockchain_id = cursor.blockchain_id), 0) AS walked,
	       ` + sqlfrag.BitcoinTreasuryHistoryOwed + ` AS owed
	  FROM recovery_holds AS hold
	  JOIN chain_signer_bindings AS signer ON signer.blockchain_id = ?
	  JOIN bitcoin_utxo_ingestion_cursors AS cursor ON cursor.blockchain_id = signer.blockchain_id
	 CROSS JOIN LATERAL (
	       SELECT block.block_time FROM chain_blocks AS block
	        WHERE block.blockchain_id = cursor.blockchain_id AND block.status = 'canonical'
	        ORDER BY block.position DESC LIMIT 1) AS scanned
	 WHERE hold.accepted_at IS NULL
	   AND scanned.block_time >= hold.opened_at + interval '` + sqlfrag.RecoveryReadMargin + `'
	   -- By the database clock too: the time a miner stamps may run ahead of it.
	   AND clock_timestamp() >= hold.opened_at + interval '` + sqlfrag.RecoveryReadMargin + `'
	   AND NOT EXISTS (
	       SELECT 1 FROM unnest(ARRAY['detected', 'confirming', 'confirmed']) AS live (state)
	        CROSS JOIN LATERAL (
	              SELECT unread.inclusion_position FROM chain_transactions AS unread
	               WHERE unread.blockchain_id = cursor.blockchain_id AND unread.state = live.state
	                 AND unread.inclusion_position >= cursor.next_position
	               ORDER BY unread.inclusion_position LIMIT 1) AS unread
	        WHERE unread.inclusion_position <= (
	              SELECT block.position FROM chain_blocks AS block
	               WHERE block.blockchain_id = cursor.blockchain_id AND block.status = 'canonical'
	                 -- Or stored by then on the database clock: a miner may stamp a block up to 2 hours ahead.
	                 AND (block.block_time < hold.opened_at + interval '` + sqlfrag.RecoveryReadMargin + `'
	                      OR block.created_at < hold.opened_at + interval '` + sqlfrag.RecoveryReadMargin + `')
	               ORDER BY block.position DESC LIMIT 1))
	   AND NOT EXISTS (SELECT 1 FROM recovery_send_readings AS reading
	                    WHERE reading.hold_id = hold.id AND reading.blockchain_id = signer.blockchain_id)`

// A page of the treasury's coins of one status past a position, in idx_bitcoin_utxos_address's order: the rest of the
// position's amount, then the smaller ones. Each arm is one range of the index, so a run of equal amounts is read once.
const treasuryCoinPage = `
	SELECT id, txid, vout, amount_sat FROM (
	       (SELECT coin.id, coin.txid, coin.vout, coin.amount_sat FROM bitcoin_utxos AS coin
	         WHERE coin.blockchain_id = ? AND coin.address = ? AND coin.status = ? AND coin.amount_sat = ?
	           AND coin.id > ?
	         ORDER BY coin.id LIMIT ?)
	       UNION ALL
	       (SELECT coin.id, coin.txid, coin.vout, coin.amount_sat FROM bitcoin_utxos AS coin
	         WHERE coin.blockchain_id = ? AND coin.address = ? AND coin.status = ? AND coin.amount_sat < ?
	         ORDER BY coin.amount_sat DESC, coin.id LIMIT ?)) AS page
	 ORDER BY amount_sat DESC, id LIMIT ?`

// Records the open recovery's reading for the network once its UTXO ingester has passed the recovery's first minutes,
// the treasury's history owes no coin, and no treasury coin is spent in the node's mempool by a transaction no intent
// here names; returns such a transaction instead, which keeps the recovery open until it confirms and is decided. A
// non-nil from resumes the reading where an earlier one stopped and keeps where this one stops.
func (s *Store) ReadRecoveryMempool(
	ctx context.Context, networkID uuid.UUID, reader MempoolReader, from *MempoolPosition,
) (string, error) {
	if s == nil || s.db == nil || ctx == nil || reader == nil {
		return "", ErrInvalidStore
	}
	db := s.db.WithContext(ctx)
	// Back to the first coin, keeping the page the node answers.
	restart := func() {
		if from != nil {
			*from = MempoolPosition{page: from.page}
		}
	}
	var due []struct {
		Hold     uuid.UUID `gorm:"column:hold_id"`
		Treasury string    `gorm:"column:treasury"`
		Walked   int64     `gorm:"column:walked"`
		Owed     bool      `gorm:"column:owed"`
	}
	if err := db.Raw(recoveryReadingState, networkID).Scan(&due).Error; err != nil {
		return "", fmt.Errorf("read whether the open recovery waits for the Bitcoin mempool: %w", err)
	}
	// A coin the treasury's history still owes may be one the old database spent: it is read once it is in the set.
	if len(due) != 1 || due[0].Owed {
		restart()
		return "", nil
	}
	at := MempoolPosition{hold: due[0].Hold, walked: due[0].Walked, amount: math.MaxInt64}
	if from != nil {
		at.page = from.page
		// A walk completed since the position was kept may have added coins before it.
		if from.hold == at.hold && from.walked == at.walked {
			at = *from
		}
	}
	treasury := due[0].Treasury
	answered := 0
	for ; at.status < len(mempoolReadingStatuses); at.status, at.amount, at.id = at.status+1, math.MaxInt64, uuid.Nil {
		for {
			page, status := at.pageSize(), mempoolReadingStatuses[at.status]
			var coins []struct {
				ID     uuid.UUID `gorm:"column:id"`
				TxID   string    `gorm:"column:txid"`
				Vout   uint32    `gorm:"column:vout"`
				Amount int64     `gorm:"column:amount_sat"`
			}
			if err := db.Raw(treasuryCoinPage, networkID, treasury, status, at.amount, at.id, page,
				networkID, treasury, status, at.amount, page, page).Scan(&coins).Error; err != nil {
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
				// The call alone outlasted the reading's share: the next cycle asks half as many.
				if answered == 0 && ctx.Err() != nil && from != nil {
					from.page = max(1, page/2)
				}
				return "", fmt.Errorf("read the node's mempool for the treasury's coins: %w", err)
			}
			answered++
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
					// Read again from the first coin: once it confirms, its change may hold the next one's coin.
					restart()
					return unknown[0], nil
				}
			}
			last := coins[len(coins)-1]
			at.amount, at.id, at.read = last.Amount, last.ID, at.read+len(coins)
			if from != nil {
				*from = at
			}
		}
	}
	// Only over the coin set the reading began on: history owed now, or a walk completed since, starts it over.
	if err := db.Exec(`
		INSERT INTO recovery_send_readings (hold_id, blockchain_id)
		SELECT state.hold_id, state.blockchain_id FROM (`+recoveryReadingState+`) AS state
		 WHERE NOT state.owed AND state.walked = ?
		ON CONFLICT (hold_id, blockchain_id) DO NOTHING`, networkID, at.walked).Error; err != nil {
		return "", fmt.Errorf("record the Bitcoin mempool reading for the open recovery: %w", err)
	}
	restart()
	return "", nil
}
