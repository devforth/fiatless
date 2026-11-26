package constants

import "github.com/google/uuid"

// Never change: coins.id derives from it in every environment.
var CoinIDNamespace = uuid.MustParse("9b1c0de5-3f7a-4e2b-8c6d-1a2b3c4d5e6f")

// From Code, never the symbol: symbols change and collide.
func DeriveCoinID(code string) uuid.UUID {
	return uuid.NewSHA1(CoinIDNamespace, []byte(code))
}

type Coin struct {
	Code        string // immutable: the coin ID derives from it
	Name        string
	Symbol      string
	LogoURL     string
	RateSources map[string]string // seed only; runtime reads coins.meta.rate_sources
	IsActive    bool
}

func (c Coin) CoinID() uuid.UUID {
	return DeriveCoinID(c.Code)
}

// Seed data only; the live coins table is the registry.
var Coins = []Coin{
	{
		Code: "trx", Name: "TRON", Symbol: "TRX", LogoURL: "/static/trx.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "TRXUSD", "bitfinex": "tTRXUSD", "bitstamp": "trxusd", "gemini": "trxusd", "btse": "TRX-USD"},
	},
	{
		Code: "eth", Name: "Ethereum", Symbol: "ETH", LogoURL: "/static/eth.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "XETHZUSD", "bitfinex": "tETHUSD", "bitstamp": "ethusd", "gemini": "ethusd", "btse": "ETH-USD"},
	},
	{
		Code: "bnb", Name: "BNB", Symbol: "BNB", LogoURL: "/static/bnb.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "BNBUSD", "bitstamp": "bnbusd", "gemini": "bnbusd", "btse": "BNB-USD"},
	},
	{
		Code: "btc", Name: "Bitcoin", Symbol: "BTC", LogoURL: "/static/btc.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "XXBTZUSD", "bitfinex": "tBTCUSD", "bitstamp": "btcusd", "gemini": "btcusd", "btse": "BTC-USD"},
	},
	{
		Code: "sol", Name: "Solana", Symbol: "SOL", LogoURL: "/static/sol.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "SOLUSD", "bitfinex": "tSOLUSD", "bitstamp": "solusd", "gemini": "solusd", "btse": "SOL-USD"},
	},
	{
		Code: "xrp", Name: "XRP", Symbol: "XRP", LogoURL: "/static/xrp.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "XXRPZUSD", "bitfinex": "tXRPUSD", "bitstamp": "xrpusd", "gemini": "xrpusd", "btse": "XRP-USD"},
	},
	{
		Code: "usdt", Name: "Tether USD", Symbol: "USDT", LogoURL: "/static/usdt.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "USDTZUSD", "bitfinex": "tUSTUSD", "bitstamp": "usdtusd", "gemini": "usdtusd"},
	},
	{
		Code: "usdc", Name: "USD Coin", Symbol: "USDC", LogoURL: "/static/usdc.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "USDCUSD", "bitfinex": "tUDCUSD", "bitstamp": "usdcusd", "gemini": "usdcusd"},
	},
}
