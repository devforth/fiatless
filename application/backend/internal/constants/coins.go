package constants

import (
	"fiatless/internal/models"

	"github.com/google/uuid"
)

// Never change: token IDs derive from it.
var TokenIDNamespace = uuid.MustParse("b6c0f8a2-1d3e-4c5a-9f6b-0e1d2c3b4a59")

// Never change: coins.id derives from it in every environment.
var CoinIDNamespace = uuid.MustParse("9b1c0de5-3f7a-4e2b-8c6d-1a2b3c4d5e6f")

func DeriveTokenID(blockchainID uuid.UUID, contractAddress string) uuid.UUID {
	return uuid.NewSHA1(TokenIDNamespace, []byte(blockchainID.String()+"|"+contractAddress))
}

// From Code, never the symbol: symbols change and collide.
func DeriveCoinID(code string) uuid.UUID {
	return uuid.NewSHA1(CoinIDNamespace, []byte(code))
}

type Deployment struct {
	BlockchainID string
	Address      string // "" for a native coin
	Type         models.TokenType
	Decimals     int // differs by chain: BSC USDT has 18
}

func (d Deployment) TokenID() uuid.UUID {
	return DeriveTokenID(uuid.MustParse(d.BlockchainID), d.Address)
}

type Coin struct {
	Code        string // immutable: the coin ID derives from it
	Name        string
	Symbol      string
	LogoURL     string
	RateSources map[string]string // seed only; runtime reads coins.meta.rate_sources
	IsActive    bool
	Deployments []Deployment
}

func (c Coin) CoinID() uuid.UUID {
	return DeriveCoinID(c.Code)
}

// Seed data only; the live coins table is the registry.
var Coins = []Coin{
	{
		Code: "trx", Name: "Tron", Symbol: "TRX", LogoURL: "/static/trx.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "TRXUSD", "bitfinex": "tTRXUSD", "bitstamp": "trxusd", "gemini": "trxusd", "coinranking": "qUhEFk1I61atv"},
		Deployments: []Deployment{
			{BlockchainID: TronMainnetBlockchainID, Type: models.TokenTypeNative, Decimals: 6},
			{BlockchainID: TronNileBlockchainID, Type: models.TokenTypeNative, Decimals: 6},
		},
	},
	{
		Code: "eth", Name: "Ethereum", Symbol: "ETH", LogoURL: "/static/eth.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "XETHZUSD", "bitfinex": "tETHUSD", "bitstamp": "ethusd", "gemini": "ethusd", "coinranking": "razxDUgYGNAdQ"},
		Deployments: []Deployment{
			{BlockchainID: EthereumMainnetBlockchainID, Type: models.TokenTypeNative, Decimals: 18},
			{BlockchainID: EthereumSepoliaBlockchainID, Type: models.TokenTypeNative, Decimals: 18},
		},
	},
	{
		Code: "bnb", Name: "Binance Smart Chain", Symbol: "BNB", LogoURL: "/static/bnb.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "BNBUSD", "bitstamp": "bnbusd", "gemini": "bnbusd", "coinranking": "WcwrkfNI4FUAe"},
		Deployments: []Deployment{
			{BlockchainID: BSCMainnetBlockchainID, Type: models.TokenTypeNative, Decimals: 18},
			{BlockchainID: BSCTestnetBlockchainID, Type: models.TokenTypeNative, Decimals: 18},
		},
	},
	{
		Code: "btc", Name: "Bitcoin", Symbol: "BTC", LogoURL: "/static/btc.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "XXBTZUSD", "bitfinex": "tBTCUSD", "bitstamp": "btcusd", "gemini": "btcusd", "coinranking": "Qwsogvtv82FCd"},
		Deployments: []Deployment{
			{BlockchainID: BitcoinMainnetBlockchainID, Type: models.TokenTypeNative, Decimals: 8},
			{BlockchainID: BitcoinSignetBlockchainID, Type: models.TokenTypeNative, Decimals: 8},
		},
	},
	{
		Code: "sol", Name: "Solana", Symbol: "SOL", LogoURL: "/static/sol.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "SOLUSD", "bitfinex": "tSOLUSD", "bitstamp": "solusd", "gemini": "solusd", "coinranking": "zNZHO_Sjf"},
		Deployments: []Deployment{
			{BlockchainID: SolanaMainnetBlockchainID, Type: models.TokenTypeNative, Decimals: 9},
			{BlockchainID: SolanaDevnetBlockchainID, Type: models.TokenTypeNative, Decimals: 9},
		},
	},
	{
		Code: "xrp", Name: "XRPL", Symbol: "XRP", LogoURL: "/static/xrp.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "XXRPZUSD", "bitfinex": "tXRPUSD", "bitstamp": "xrpusd", "gemini": "xrpusd", "coinranking": "-l8Mn2pVlRs-p"},
		Deployments: []Deployment{
			{BlockchainID: XRPLMainnetBlockchainID, Type: models.TokenTypeNative, Decimals: XRPLDecimals},
			{BlockchainID: XRPLTestnetBlockchainID, Type: models.TokenTypeNative, Decimals: XRPLDecimals},
		},
	},
	{
		Code: "usdt", Name: "USD Tether", Symbol: "USDT", LogoURL: "/static/usdt.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "USDTZUSD", "bitfinex": "tUSTUSD", "bitstamp": "usdtusd", "gemini": "usdtusd", "coinranking": "HIVsRcGKkPFtW"},
		Deployments: []Deployment{
			{BlockchainID: TronMainnetBlockchainID, Address: "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", Type: models.TokenTypeTRC20, Decimals: 6},
			{BlockchainID: EthereumMainnetBlockchainID, Address: "0xdAC17F958D2ee523a2206206994597C13D831ec7", Type: models.TokenTypeERC20, Decimals: 6},
			{BlockchainID: BSCMainnetBlockchainID, Address: "0x55d398326f99059ff775485246999027b3197955", Type: models.TokenTypeBEP20, Decimals: 18},
			{BlockchainID: BSCTestnetBlockchainID, Address: "0x337610d27c682E347C9cD60BD4b3b107C9d34dDd", Type: models.TokenTypeBEP20, Decimals: 18},
		},
	},
	{
		Code: "usdc", Name: "USD Coin", Symbol: "USDC", LogoURL: "/static/usdc.svg", IsActive: true,
		RateSources: map[string]string{"kraken": "USDCUSD", "bitfinex": "tUDCUSD", "bitstamp": "usdcusd", "gemini": "usdcusd", "coinranking": "aKzUVe4Hh_CON"},
		Deployments: []Deployment{
			{BlockchainID: EthereumMainnetBlockchainID, Address: "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48", Type: models.TokenTypeERC20, Decimals: 6},
			{BlockchainID: EthereumSepoliaBlockchainID, Address: "0x94a9D9AC8a22534E3FaCa9F4e7F2E2cf85d5E4C8", Type: models.TokenTypeERC20, Decimals: 6},
		},
	},
}
