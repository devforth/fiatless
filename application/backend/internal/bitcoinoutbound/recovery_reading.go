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

// The node's best block. A mempool holds what the blocks up to it do not, so a reading says nothing without it.
type Tip struct {
	Position int64  `json:"blocks"`
	Hash     string `json:"bestblockhash"`
}

// The node's mempool: the tip it stands at, once it is whole, and which transaction spends each coin there, if any.
type MempoolReader interface {
	Tip(ctx context.Context) (Tip, error)
	MempoolSpenders(ctx context.Context, outpoints []Outpoint) ([]string, error)
}

// One answer holds both, so the hash is the block at that height. None while the node loads its saved mempool: it
// answers already, and a coin whose spender is not loaded yet reads as unspent.
func (n *NodeRPC) Tip(ctx context.Context) (Tip, error) {
	if n == nil || n.client == nil {
		return Tip{}, errors.New("bitcoin outbound node is not initialized")
	}
	raw, err := n.client.Call(ctx, "getblockchaininfo")
	if err != nil {
		return Tip{}, err
	}
	var tip Tip
	if err := json.Unmarshal(raw, &tip); err != nil || tip.Hash == "" {
		return Tip{}, fmt.Errorf("bitcoin getblockchaininfo named no best block: %v", err)
	}
	tip.Hash = normalizeNodeTxID(tip.Hash)
	if raw, err = n.client.Call(ctx, "getmempoolinfo"); err != nil {
		return Tip{}, err
	}
	var mempool struct {
		Loaded bool `json:"loaded"`
	}
	if err := json.Unmarshal(raw, &mempool); err != nil {
		return Tip{}, fmt.Errorf("decode bitcoin getmempoolinfo: %w", err)
	}
	if !mempool.Loaded {
		return Tip{}, errors.New("the Bitcoin node is still loading its saved mempool (getmempoolinfo: loaded is not true)")
	}
	return tip, nil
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

// Where a reading cut short resumes: past the clean pages it read for the recovery, over the treasury walk and at the
// node's tip it began on; the status after the treasury's two is the held payments' coins. A restart reads from the
// first coin.
type MempoolPosition struct {
	hold   uuid.UUID
	walked int64
	tip    Tip
	status int
	amount int64
	id     uuid.UUID
	// A spender no intent here names, met on a page before.
	unknown string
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

// The open recovery's reading on the network, due once its scanner has read past the recovery's first minutes and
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
	               ORDER BY block.position DESC LIMIT 1))`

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

// The same for the coins of the payments that wait for their shop or are on their way to its address: the old database
// may have sent one there. Reserved or not in one pass.
const heldCoinPage = `
	SELECT coin.id, coin.txid, coin.vout, coin.amount_sat
	  FROM (SELECT chain_transaction_id, deposit_wallet_id FROM payment_holds
	         WHERE blockchain_id = ? AND status IN ('waiting', 'needs_approval', 'sending') OFFSET 0) AS hold
	 CROSS JOIN LATERAL (
	       SELECT tx_hash FROM chain_transactions WHERE id = hold.chain_transaction_id OFFSET 0) AS payment
	 CROSS JOIN LATERAL (SELECT address FROM deposit_wallets WHERE id = hold.deposit_wallet_id OFFSET 0) AS deposit
	 CROSS JOIN LATERAL (
	       SELECT id, txid, vout, amount_sat FROM bitcoin_utxos
	        WHERE blockchain_id = ? AND txid = payment.tx_hash AND address = deposit.address
	          AND status IN ('reserved', 'available') OFFSET 0) AS coin
	 WHERE coin.amount_sat < ? OR coin.amount_sat = ? AND coin.id > ?
	 ORDER BY coin.amount_sat DESC, coin.id LIMIT ?`

// Records the open recovery's reading for the network, in place of its last one, once its UTXO ingester has passed the
// recovery's first minutes, the treasury's history owes no coin, and no coin of the treasury or of a held payment is
// spent in the node's mempool by a transaction no intent here names; returns such a transaction instead, and keeps the
// hash of each one met: the recovery stays open until a block here holds it, though the node may show it no more. The
// reading carries the node's tip, the same before and after its calls: the accept counts it while that block is
// canonical here, so a transaction is in the mempool, seen, or in a block the scanner read. A non-nil from resumes the
// reading where an earlier one stopped and keeps where this one stops.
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
	tip, err := reader.Tip(ctx)
	if err != nil {
		// The pages kept may be a restarted node's, read while it loaded. A reading out of time keeps its place.
		if ctx.Err() == nil {
			restart()
		}
		return "", fmt.Errorf("read the node's tip: %w", err)
	}
	at := MempoolPosition{hold: due[0].Hold, walked: due[0].Walked, tip: tip, amount: math.MaxInt64}
	if from != nil {
		at.page = from.page
		// A walk completed since the position was kept may have added coins before it, and a block taken a transaction
		// out of the pages read.
		// shortcut: a reading longer than the time between two blocks never ends, keep the pages while the chain only grows.
		if from.hold == at.hold && from.walked == at.walked && from.tip == at.tip {
			at = *from
		}
	}
	treasury := due[0].Treasury
	answered := 0
	for ; at.status <= len(mempoolReadingStatuses); at.status, at.amount, at.id = at.status+1, math.MaxInt64, uuid.Nil {
		for {
			page := at.pageSize()
			query, args := heldCoinPage, []any{networkID, networkID, at.amount, at.amount, at.id, page}
			if at.status < len(mempoolReadingStatuses) {
				status := mempoolReadingStatuses[at.status]
				query, args = treasuryCoinPage, []any{networkID, treasury, status, at.amount, at.id, page,
					networkID, treasury, status, at.amount, page, page}
			}
			var coins []struct {
				ID     uuid.UUID `gorm:"column:id"`
				TxID   string    `gorm:"column:txid"`
				Vout   uint32    `gorm:"column:vout"`
				Amount int64     `gorm:"column:amount_sat"`
			}
			if err := db.Raw(query, args...).Scan(&coins).Error; err != nil {
				return "", fmt.Errorf("read the treasury's and the held payments' coins: %w", err)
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
				return "", fmt.Errorf("read the node's mempool for the treasury's and the held payments' coins: %w", err)
			}
			answered++
			if len(spenders) > 0 {
				var unknown []string
				if err := db.Raw(`
					SELECT spender FROM unnest(?::text[]) AS spender
					 WHERE NOT EXISTS (SELECT 1 FROM bitcoin_transaction_intents AS intent
					                    WHERE intent.blockchain_id = ? AND intent.txid = spender)
					   AND NOT EXISTS (SELECT 1 FROM bitcoin_sweep_intents AS intent
					                    WHERE intent.blockchain_id = ? AND intent.txid = spender)`,
					sqlfrag.TextArray(spenders), networkID, networkID).Scan(&unknown).Error; err != nil {
					return "", fmt.Errorf("match the mempool's spenders to our intents: %w", err)
				}
				if len(unknown) > 0 {
					// Kept at once, and the pages after it are read too: a node that dies shows none of them again.
					if err := db.Exec(`
						INSERT INTO recovery_send_readings (hold_id, blockchain_id, seen_txids) VALUES (?, ?, ?::text[])
						ON CONFLICT (hold_id, blockchain_id) DO UPDATE SET tip_position = NULL, tip_hash = NULL,
						   seen_txids = ARRAY(SELECT unnest(recovery_send_readings.seen_txids)
						                      UNION SELECT unnest(EXCLUDED.seen_txids))`,
						at.hold, networkID, sqlfrag.TextArray(unknown)).Error; err != nil {
						return "", fmt.Errorf("record the transactions in the Bitcoin mempool for the open recovery: %w", err)
					}
					at.unknown = unknown[0]
				}
			}
			last := coins[len(coins)-1]
			at.amount, at.id, at.read = last.Amount, last.ID, at.read+len(coins)
			if from != nil {
				*from = at
			}
		}
	}
	if at.unknown != "" {
		// Read again from the first coin: once it confirms, its change may hold the next one's coin.
		restart()
		return at.unknown, nil
	}
	after, err := reader.Tip(ctx)
	if err != nil {
		if ctx.Err() == nil {
			restart()
		}
		return "", fmt.Errorf("read the node's tip again: %w", err)
	}
	if after != tip {
		restart()
		return "", nil
	}
	// Only over the coin set the reading began on: history owed now, or a walk completed since, starts it over.
	if err := db.Exec(`
		INSERT INTO recovery_send_readings (hold_id, blockchain_id, tip_position, tip_hash)
		SELECT state.hold_id, state.blockchain_id, ?, ? FROM (`+recoveryReadingState+`) AS state
		 WHERE NOT state.owed AND state.walked = ?
		ON CONFLICT (hold_id, blockchain_id) DO UPDATE
		   SET tip_position = EXCLUDED.tip_position, tip_hash = EXCLUDED.tip_hash`, tip.Position, tip.Hash, networkID,
		at.walked).Error; err != nil {
		return "", fmt.Errorf("record the Bitcoin mempool reading for the open recovery: %w", err)
	}
	restart()
	return "", nil
}
