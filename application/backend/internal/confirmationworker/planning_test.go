package confirmationworker

import (
	"fmt"
	"strings"
	"testing"
	"time"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
)

// Autovacuum publishes a table's rows (VACUUM) before their distinct counts (ANALYZE). A generic plan remade between the
// two is costed so high that PostgreSQL plans every later call anew, however good the statistics become. The statements
// that decide a transaction keep their plans through it: none is planned for a payment.
func TestADecisionsStatementsKeepTheirPlans(t *testing.T) {
	const payments = 12
	f := seedEVMCustomersOn(t, "97")
	var block []chainevm.Observation
	for index, customer := range seedCustomers(t, f, "c9", payments, f.token) {
		paid := dustTo(f, []string{customer})
		paid.TxHash, paid.TransactionIndex = fmt.Sprintf("0x%064x", 0xf1a0+index), uint64(index)
		block = append(block, paid)
	}
	node := &forkingNode[chainevm.Observation]{tip: 10, fork: "a", at: map[string]uint64{"a": 12}, payload: block,
		stamp: stampEVM, prefix: "0x", started: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	_, run := bscScanner(t, f, node)
	node.move("a", 15)
	runPast(t, f.db, f.blockchainID, chainevm.Stream, 14, 6, run, bscLeaseWait)

	runtime := runtimeConnection(t, f.db)
	pool, err := runtime.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	processor, err := NewProcessor(runtime, "planning")
	if err != nil {
		t.Fatal(err)
	}
	if result, err := evmConfirmation(processor, f.blockchainID)(); err != nil || result.Processed != payments {
		t.Fatalf("confirmed %+v, %v; want %d payments", result, err, payments)
	}
	var asked []struct {
		Statement       string
		Generic, Custom int64
	}
	if err := runtime.Raw(`
		SELECT statement, generic_plans AS generic, custom_plans AS custom FROM pg_prepared_statements
		 WHERE generic_plans + custom_plans >= ?`, payments).Scan(&asked).Error; err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"payment_event", "treasury_funding_gates gate", "holder AS", `UPDATE "chain_events"`} {
		found := false
		for _, statement := range asked {
			if !strings.Contains(statement.Statement, name) {
				continue
			}
			found = true
			if statement.Custom > 0 {
				t.Errorf("%d payments planned the statement of %s anew %d times, want its kept plan each time",
					payments, name, statement.Custom)
			}
		}
		if !found {
			t.Errorf("none of the %d statements asked per payment mentions %s", len(asked), name)
		}
	}
	for _, statement := range asked {
		t.Logf("%3d custom %3d generic  %.90s", statement.Custom, statement.Generic,
			strings.Join(strings.Fields(statement.Statement), " "))
	}
}
