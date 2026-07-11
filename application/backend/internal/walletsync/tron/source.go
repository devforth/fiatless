// Package tron adapts the public Tronscan API to the wallet history sync
// engine: one Source per Tron blockchain, serving the tron_trx (native) and
// tron_trc20 (per-contract) streams.
//
// Tronscan is newest-first and paginated, with no block-number cursor, so this
// source syncs by timestamp window. The engine's cursor holds a high-water
// timestamp; each run re-scans a small overlap below it (TronscanOverlapMS)
// because rows can be indexed slightly late. A window larger than one run's
// page budget is drained across calls by offset within a fixed
// start_timestamp window: the in-progress offset and the pending high-water
// mark ride in the cursor's page token, so a fresh wallet's full-history
// backfill resumes at the right depth instead of forever re-reading the newest
// page. (A row inserted mid-drain could shift offsets and be missed on this
// pass; the next run's overlap re-scan from the committed high-water catches
// it.)
package tron

import (
	"context"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/walletsync"
	"fiatless/pkg/services/tronscan"
)

// trxDecimals is the fixed precision of native TRX (amounts arrive in SUN).
const trxDecimals = 6

// Config bounds one FetchWindow call and sets the late-indexing overlap.
type Config struct {
	// OverlapMS re-scans this many milliseconds below the cursor each run to
	// catch late-indexed rows. Idempotent inserts absorb the re-reads.
	OverlapMS int64
	PageSize  int
	MaxPages  int
}

func (c Config) withDefaults() Config {
	if c.OverlapMS < 0 {
		c.OverlapMS = 0
	}
	if c.PageSize <= 0 {
		c.PageSize = 50
	}
	if c.MaxPages <= 0 {
		c.MaxPages = 5
	}
	return c
}

type Source struct {
	blockchainID    uuid.UUID
	trxTokenID      uuid.UUID
	walletAddresses func() ([]string, error)
	client          *tronscan.Client
	repos           *repositories.Repositories
	cfg             Config
}

func NewSource(
	blockchainID uuid.UUID,
	trxTokenID uuid.UUID,
	walletAddresses func() ([]string, error),
	client *tronscan.Client,
	repos *repositories.Repositories,
	cfg Config,
) *Source {
	return &Source{
		blockchainID:    blockchainID,
		trxTokenID:      trxTokenID,
		walletAddresses: walletAddresses,
		client:          client,
		repos:           repos,
		cfg:             cfg.withDefaults(),
	}
}

func (s *Source) Provider() walletsync.Provider { return walletsync.ProviderTronscan }
func (s *Source) BlockchainID() uuid.UUID       { return s.blockchainID }

// Jobs is the wallet × stream matrix: one native TRX stream per wallet plus
// one TRC20 stream per wallet per active TRC20 contract.
func (s *Source) Jobs(ctx context.Context) ([]walletsync.StreamJob, error) {
	addresses, err := s.walletAddresses()
	if err != nil {
		return nil, fmt.Errorf("list tron wallets: %w", err)
	}
	tokens, err := s.repos.Token.GetActiveTokens(ctx, &models.Token{BlockchainID: s.blockchainID})
	if err != nil {
		return nil, fmt.Errorf("load active tron tokens: %w", err)
	}

	var trc20 []models.Token
	for i := range tokens {
		if tokens[i].Type == models.TokenTypeTRC20 && tokens[i].ContractAddress != nil {
			trc20 = append(trc20, tokens[i])
		}
	}

	var jobs []walletsync.StreamJob
	for _, addr := range addresses {
		jobs = append(jobs, walletsync.StreamJob{
			Stream:        walletsync.StreamTronTRX,
			WalletAddress: addr,
			TokenID:       s.trxTokenID,
			TokenDecimals: trxDecimals,
		})
		for _, token := range trc20 {
			contract := *token.ContractAddress
			jobs = append(jobs, walletsync.StreamJob{
				Stream:        walletsync.StreamTronTRC20,
				WalletAddress: addr,
				TokenID:       token.ID,
				TokenContract: &contract,
				TokenDecimals: token.Decimals,
			})
		}
	}
	return jobs, nil
}

// tsEvent is one decoded row plus its millisecond timestamp, the unit this
// source cursors by.
type tsEvent struct {
	ts int64
	ev walletsync.TransferEvent
}

// FetchWindow drains, newest-first, the window [cursorTS - overlap, now] for
// one job, walking backward in time when a single run's page budget is not
// enough. It returns the movements found and the advanced cursor.
func (s *Source) FetchWindow(ctx context.Context, job walletsync.StreamJob, cur walletsync.Cursor) (walletsync.WindowResult, error) {
	lowerMS := int64(0)
	if cur.LastBlockTimestamp != nil {
		if lowerMS = *cur.LastBlockTimestamp - s.cfg.OverlapMS; lowerMS < 0 {
			lowerMS = 0
		}
	}
	offset, pendingNewest := parseToken(cur.LastPageToken)

	controlled := func(addr string) bool { return addr == job.WalletAddress }

	var movements []walletsync.Movement
	done := false
	for page := 0; page < s.cfg.MaxPages; page++ {
		rows, err := s.fetchPage(ctx, job, lowerMS, offset)
		if err != nil {
			return walletsync.WindowResult{}, err
		}
		if len(rows) == 0 {
			done = true
			break
		}
		for _, r := range rows {
			if r.ts > pendingNewest {
				pendingNewest = r.ts
			}
			movements = append(movements, walletsync.MapTransfer(r.ev, job.TokenID, controlled)...)
		}
		offset += len(rows)
		if len(rows) < s.cfg.PageSize {
			done = true
			break
		}
	}

	next := cur
	if done {
		// Commit the high-water mark and reset the drain so the next run
		// starts a fresh overlap window from now at offset 0.
		if pendingNewest > 0 {
			hw := pendingNewest
			next.LastBlockTimestamp = &hw
		}
		next.LastPageToken = freshToken()
	} else {
		next.LastPageToken = formatToken(offset, pendingNewest)
	}
	return walletsync.WindowResult{Movements: movements, Next: next, Done: done}, nil
}

func (s *Source) fetchPage(ctx context.Context, job walletsync.StreamJob, startMS int64, offset int) ([]tsEvent, error) {
	switch job.Stream {
	case walletsync.StreamTronTRC20:
		if job.TokenContract == nil {
			return nil, fmt.Errorf("trc20 stream without contract")
		}
		page, err := s.client.ListTRC20Transfers(ctx, job.WalletAddress, *job.TokenContract, startMS, 0, offset, s.cfg.PageSize)
		if err != nil {
			return nil, err
		}
		return normalizeTRC20(page.Transfers, job.TokenDecimals), nil
	case walletsync.StreamTronTRX:
		page, err := s.client.ListTRXTransfers(ctx, job.WalletAddress, startMS, 0, offset, s.cfg.PageSize)
		if err != nil {
			return nil, err
		}
		return normalizeTRX(page.Transfers), nil
	default:
		return nil, fmt.Errorf("unknown tron stream %q", job.Stream)
	}
}

func normalizeTRC20(rows []tronscan.TRC20Transfer, decimals int) []tsEvent {
	out := make([]tsEvent, 0, len(rows))
	for _, r := range rows {
		amount, ok := scaleRaw(r.Quant, decimals)
		if !ok {
			continue
		}
		out = append(out, tsEvent{
			ts: r.BlockTS,
			ev: walletsync.TransferEvent{
				TxID:      r.TransactionID,
				From:      r.FromAddress,
				To:        r.ToAddress,
				Amount:    amount,
				Fee:       decimal.Zero,
				BlockTime: msToTime(r.BlockTS),
				Reverted:  r.Revert || !trc20Succeeded(r),
			},
		})
	}
	return out
}

// trc20Succeeded reads whichever status field the deployment populated; an
// all-empty status is treated as success (older rows omit it).
func trc20Succeeded(r tronscan.TRC20Transfer) bool {
	for _, s := range []string{r.ContractRet, r.FinalResult} {
		if s != "" && !strings.EqualFold(s, "SUCCESS") {
			return false
		}
	}
	return true
}

func normalizeTRX(rows []tronscan.TRXTransfer) []tsEvent {
	out := make([]tsEvent, 0, len(rows))
	for _, r := range rows {
		// Fee-only rows (FeeContract, empty recipient) are neither deposits
		// nor withdrawals — drop before mapping so an empty recipient never
		// looks like an outflow from a controlled sender.
		if strings.EqualFold(r.ContractType, "FeeContract") || r.Recipient() == "" {
			continue
		}
		amount, ok := scaleRaw(r.Amount.String(), trxDecimals)
		if !ok {
			continue
		}
		out = append(out, tsEvent{
			ts: r.TimestampMS(),
			ev: walletsync.TransferEvent{
				TxID:      r.Hash,
				From:      r.Sender(),
				To:        r.Recipient(),
				Amount:    amount,
				Fee:       decimal.Zero,
				BlockTime: msToTime(r.TimestampMS()),
				Reverted:  r.Revert || (r.ContractRet != "" && !strings.EqualFold(r.ContractRet, "SUCCESS")),
			},
		})
	}
	return out
}

func scaleRaw(raw string, decimals int) (decimal.Decimal, bool) {
	if raw == "" {
		return decimal.Zero, true
	}
	n, ok := new(big.Int).SetString(raw, 10)
	if !ok {
		return decimal.Zero, false
	}
	return decimal.NewFromBigInt(n, -int32(decimals)), true
}

func msToTime(ms int64) *time.Time {
	if ms <= 0 {
		return nil
	}
	t := time.UnixMilli(ms).UTC()
	return &t
}

// Drain token: "<offset>|<newestMs>". offset is where the next page resumes
// within the fixed start_timestamp window (0 = start of a fresh drain);
// newestMs is the pending high-water mark carried until the drain finishes.
// freshToken() ("0|0") marks "no drain in progress".

func freshToken() *string { return formatToken(0, 0) }

func formatToken(offset int, newestMS int64) *string {
	s := strconv.Itoa(offset) + "|" + strconv.FormatInt(newestMS, 10)
	return &s
}

func parseToken(tok *string) (offset int, newestMS int64) {
	if tok == nil {
		return 0, 0
	}
	parts := strings.SplitN(*tok, "|", 2)
	if len(parts) != 2 {
		return 0, 0
	}
	offset, _ = strconv.Atoi(parts[0])
	newestMS, _ = strconv.ParseInt(parts[1], 10, 64)
	return offset, newestMS
}
