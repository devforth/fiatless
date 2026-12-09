package confirmationworker

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/rates"
)

// The install's USD reference rates under its rate policy; the composition root sets it once, and nil keeps none.
type USDRateReader func(context.Context) ([]rates.Rate, error)

// shortcut: one reader per process, the last app.New's; pass it to each processor once a process serves two installs.
var usdRateReader atomic.Pointer[USDRateReader]

// Every processor keeps each confirmed transaction's USD rates as read.
func ReadUSDRatesWith(read USDRateReader) {
	if read == nil {
		usdRateReader.Store(nil)
		return
	}
	usdRateReader.Store(&read)
}

const (
	// A rate read, and the keep after it, each take this long at most: a slow one holds the lane twice this at most.
	usdRateTimeout = time.Second
	// Rates read once serve this long, so a burst of confirmations reads them once.
	usdRateReuse = 10 * time.Second
)

type usdRateCache struct {
	mu     sync.Mutex
	readAt time.Time
	rates  []rates.Rate
}

// The codes and prices of the rates fresh now, read again once usdRateReuse has passed; a failed read leaves none.
func (c *usdRateCache) fresh(ctx context.Context, read USDRateReader, now time.Time) (codes, prices []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readAt.IsZero() || now.Sub(c.readAt) >= usdRateReuse {
		var err error
		c.readAt = now
		if c.rates, err = read(ctx); err != nil {
			applog.L().Warn("USD rates could not be read, so transactions confirming now keep none", "error", err)
		}
	}
	for _, rate := range c.rates {
		if rate.Status == "fresh" && rate.Price != nil && rate.ExpiresAt != nil && now.Before(*rate.ExpiresAt) {
			codes, prices = append(codes, rate.CoinCode), append(prices, rate.Price.String())
		}
	}
	return codes, prices
}

// After the confirmation committed, so a slow or failing rate read never holds or fails it: the fresh USD rate of each
// asset the transaction moved, informational only, in place of any an earlier confirmation kept. A failure keeps none.
func (p *Processor) keepUSDRates(ctx context.Context, transactionID uuid.UUID) {
	read := usdRateReader.Load()
	if read == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	reading, cancel := context.WithTimeout(ctx, usdRateTimeout)
	codes, prices := p.rates.fresh(reading, *read, time.Now())
	cancel()
	// Its own bound: a write begun on the read's spent deadline broke the lane's next connection.
	ctx, cancel = context.WithTimeout(ctx, usdRateTimeout)
	defer cancel()
	if err := p.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`DELETE FROM transaction_usd_rates WHERE chain_transaction_id = ?`, transactionID).Error; err != nil ||
			len(codes) == 0 {
			return err
		}
		return tx.Exec(`
			INSERT INTO transaction_usd_rates (chain_transaction_id, chain_asset_id, usd_rate)
			SELECT ?, asset.id, rate.price
			  FROM (SELECT DISTINCT effect.chain_asset_id
			          FROM (SELECT event.id FROM chain_events AS event
			                 WHERE event.chain_transaction_id = ? AND event.status <> 'orphaned' OFFSET 0) AS event
			         CROSS JOIN LATERAL (
			               SELECT effect.chain_asset_id FROM chain_effects AS effect WHERE effect.event_id = event.id
			               OFFSET 0) AS effect) AS moved
			  JOIN chain_assets AS asset ON asset.id = moved.chain_asset_id
			  JOIN coins AS coin ON coin.id = asset.coin_id
			  JOIN unnest(?::text[], ?::numeric[]) AS rate (code, price) ON rate.code = coin.code`,
			transactionID, transactionID, textArray(codes), textArray(prices)).Error
	}); err != nil {
		applog.L().Warn("a confirmed transaction keeps no USD rate", "transaction", transactionID, "error", err)
	}
}
