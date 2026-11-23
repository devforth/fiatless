package repositories_test

// Migration 161's console reads, declared beside the role boundary's list (database_role_boundary_test.go), which
// another lane holds this wave; fold them into it when that lane is merged.
func init() {
	databaseRoleAdminReads = append(databaseRoleAdminReads,
		// The Cases page: undecided arrivals per payment, counted for its badge, and sweep cases for the badge.
		"unrequested_arrivals", "unrequested_arrival_incidents", "unrequested_arrival_payments",
		"evm_sweep_reconciliation_cases",
		// An asset's coin symbol, a view, so no read needs chain_assets or the legacy tokens; what an address asked for.
		"chain_asset_symbols", "deposit_wallet_requested_assets",
		// What moved the money where the ledger counts more at a customer address; a view, no address.
		"deposit_gap_outflows",
	)
}
