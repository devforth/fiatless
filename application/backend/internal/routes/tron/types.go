package tron

type GetBalanceRequest struct {
	Address          string `in:"path=address"`
	IncludeTRX       bool   `in:"query=include_trx"`
	IncludeResources bool   `in:"query=include_resources"`
	IncludeTRC20     bool   `in:"query=include_trc20"`
	IncludeTRC10     bool   `in:"query=include_trc10"`
}
