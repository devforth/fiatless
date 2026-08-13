package xrpl

type GetBalanceRequest struct {
	Address string `in:"path=address"`
}

type GetBalanceResponse struct {
	Balance string `json:"xrp_balance"`
}
