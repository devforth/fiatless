package guards

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A family, namespace, protocol, chain-code or asset-standard literal, or a family's stream: what a rule for one family
// is spelled with. Also two keys only one family writes: a UTXO decoder's spent-coin effect key and an XRPL issuer.
var familyLiteral = regexp.MustCompile("[\"'`]\\^?(?:eip155|bip122|evm|tron|bitcoin|solana|xrpl|ethereum|bsc)" +
	"(?:_(?:erc20|trc10|trc20|spl|token_2022|issued))?[\"'`:-]|live:(?:evm|tron|bitcoin|solana|xrpl):|'in:'|'issuer'")

// A family's own package, file or SQL function: anything named after one family.
var familyName = regexp.MustCompile(`^(?:evm|tron|bitcoin|solana|xrpl|ethereum)`)

// Shared, yet one family's by construction: the composition root, external services each serving one family,
// generated code and test support.
var familyOwnedDirs = []string{
	"internal/app/chains", "internal/mainnetcorpus", "internal/testutil", "pkg/proto", "pkg/services",
	"internal/chainsync/canonical/canonicaltest", "internal/repositories/repositoriestest",
}

// Today's family literals per shared production Go file and per shared SQL function. A rule for one family enters
// shared money code only through a named dispatch point (CONTRIBUTING.md): a new literal fails here until it is
// listed, and the lane report names it. A count that falls is lowered with it.
var (
	sharedGoFamilyLiterals = map[string]int{
		"internal/assets/identity.go":                   9,
		"internal/confirmationworker/outbound_link.go":  1,
		"internal/confirmationworker/outbound_reorg.go": 1,
		"internal/confirmationworker/treasury.go":       3,
		"internal/confirmationworker/unrequested.go":    1,
		"internal/constants/chains.go":                  6,
		"internal/depositrecon/recon.go":                6,
		"internal/historybackfill/enrollment.go":        1,
		"internal/ledger/wire.go":                       4, // the signers' wire widths by chain code: ledger.MaxTransferAtomic
		"internal/models/chain_events.go":               6,
		"internal/ops/cli.go":                           3, // each family door's command name
		"internal/ops/consumed_payout.go":               1,
		"internal/ops/fail_payout.go":                   3,
		"internal/ops/payment_arrivals.go":              5,
		"internal/ops/reanchor.go":                      1,
		"internal/ops/recovery.go":                      7, // effectAtTreasury, evmNamespace, pendingSendReadings, recoveryExpiryBlocks (2), the coin and issuer checks
		"internal/ops/spent_payout.go":                  1,
		"internal/ops/unrequested_arrival.go":           1,
		"internal/outbound/claim.go":                    3,
		"internal/outbound/settlement.go":               2,
		"internal/repositories/external_api.go":         9, // chainFamily: a chain code's public family (Network.family)
		"internal/routes/blockchains/routes.go":         1,
		"internal/sqlfrag/sqlfrag.go":                   2,  // NoRepeatHold reads an XRPL issuer as withdrawal_transfer_movement does
		"internal/sweeps/profile.go":                    13, // the sweep families by namespace: namespace, stream, token key prefix, evm- chain code
		"internal/treasurycustody/evaluate.go":          2,
		"internal/treasurycustody/overview.go":          17, // treasuryPaysHold: Solana's treasury pays its sweeps' fees
		"internal/treasurycustody/payable.go":           5,
		"internal/treasuryreaders/record.go":            1,
		"internal/withdrawaldestination/destination.go": 13,
		"pkg/chainhash/chainhash.go":                    5,
	}

	// Files named after one family inside a shared package: a family's own door, reader or model, reached by name
	// from shared code. Each is listed, so a family-named file is a decision and never a way past the pins above.
	familyFilesInSharedPackages = map[string]int{
		"internal/ops/evm_untraceable_pass.go":         1,
		"internal/ops/solana_unreadable_check.go":      2,
		"internal/ops/tron_unreadable_check.go":        2,
		"internal/routes/transactions/bitcoin_flow.go": 2,
		"internal/sweeps/evm.go":                       0,
		"internal/sweeps/solana.go":                    1, // its fee policy version
		"internal/sweeps/tron.go":                      1, // its fee policy version
		"internal/sweeps/xrpl.go":                      1, // its fee policy version
		"internal/treasuryreaders/evm.go":              1,
		"internal/treasuryreaders/solana.go":           1,
		"internal/treasuryreaders/tron.go":             1,
		"internal/treasuryreaders/tron_node.go":        0,
		"internal/withdrawaldestination/bitcoin.go":    0,
		"internal/withdrawaldestination/evm.go":        0,
		"internal/withdrawaldestination/xrpl.go":       0,
	}

	sharedSQLFamilyLiterals = map[string]int{
		"acquire_address_lane_lock(uuid,text)":        5, // each account family's address rule, and the lock key's old name
		"effect_address_spelling(text,text)":          1, // the console views' address spelling, kept in the movements
		"name_requested_effect_at_insert()":           2,
		"protect_withdrawal_identity_and_lifecycle()": 1,
		"protect_withdrawal_lease_fence()":            1,
		"queue_late_work_of_gate()":                   1,
		"treasury_takes_root(text,uuid)":              1, // treasurycustody's treasury spelling, kept in the total
		"validate_new_outbound_broadcast_attempt()":   1,
		"validate_signed_transaction_intent()":        1,
		// each family's sender proof and fee effect, by namespace: the fee posting's one dispatch point
		"validate_withdrawal_fee_posting(ledger_postings,text,text,uuid,numeric,text,text,text,text)": 5,
		// EVM's bound-signer arm, and each family's name in the paired-transfer refusal
		"validate_withdrawal_principal_posting(ledger_postings,text,uuid,numeric,uuid,boolean,text,text,text,text)": 7,
		"validate_withdrawal_confirmation_ledger_link()":                                                            1,
		"withdrawal_transfer_movement(uuid,uuid)":                                                                   5, // XRPL's tag arm, by name: xrpl_transfer_names_payout
		"withdrawal_transfer_shortfall(uuid,uuid)":                                                                  5,
	}
)

func countFamilyLiterals(text, comment string) int {
	count := 0
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), comment) {
			count += len(familyLiteral.FindAllString(line, -1))
		}
	}
	return count
}

func requireFamilyLiteralsPinned(t *testing.T, kind string, pinned, found map[string]int) {
	t.Helper()
	var drift []string
	for name, count := range found {
		if was, ok := pinned[name]; !ok {
			drift = append(drift, fmt.Sprintf("\t%q: %d, // not listed", name, count))
		} else if was != count {
			drift = append(drift, fmt.Sprintf("\t%q: %d, // was %d", name, count, was))
		}
	}
	for name, count := range pinned {
		if _, ok := found[name]; !ok {
			drift = append(drift, fmt.Sprintf("\t%q: 0, // was %d: drop the pin", name, count))
		}
	}
	if len(drift) > 0 {
		sort.Strings(drift)
		t.Errorf("family literals in shared %s moved from their pins. A rule for one family enters shared money "+
			"code only through a named dispatch point (CONTRIBUTING.md); if this one does, pin it and name it in "+
			"the lane report:\n%s", kind, strings.Join(drift, "\n"))
	}
}

func TestEverySharedGoFileHoldsOnlyItsPinnedFamilyLiterals(t *testing.T) {
	root := filepath.Dir(testutil.MigrationsDir(t))
	found, familyFiles := map[string]int{}, map[string]int{}
	for _, top := range []string{"cmd", "internal", "pkg"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			relative = filepath.ToSlash(relative)
			if entry.IsDir() {
				for _, owned := range familyOwnedDirs {
					if relative == owned {
						return filepath.SkipDir
					}
				}
				if familyName.MatchString(entry.Name()) {
					return filepath.SkipDir
				}
				return nil
			}
			name := entry.Name()
			if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") ||
				strings.HasSuffix(name, ".pb.go") {
				return nil
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if count := countFamilyLiterals(string(body), "//"); familyName.MatchString(name) {
				familyFiles[relative] = count
			} else if count > 0 {
				found[relative] = count
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", top, err)
		}
	}
	requireFamilyLiteralsPinned(t, "Go files", sharedGoFamilyLiterals, found)
	requireFamilyLiteralsPinned(t, "packages' family-named Go files", familyFilesInSharedPackages, familyFiles)
}

func TestEverySharedSQLFunctionHoldsOnlyItsPinnedFamilyLiterals(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	var functions []struct {
		Name   string `gorm:"column:name"`
		Source string `gorm:"column:source"`
	}
	if err := db.Raw(`
		SELECT regexp_replace(p.oid::regprocedure::text, '^public\.', '') AS name, p.prosrc AS source
		  FROM pg_proc AS p
		  JOIN pg_namespace AS n ON n.oid = p.pronamespace
		 WHERE n.nspname = 'public'`).Scan(&functions).Error; err != nil {
		t.Fatalf("read the functions: %v", err)
	}
	found := map[string]int{}
	for _, function := range functions {
		owned := false
		for _, word := range strings.Split(function.Name[:strings.Index(function.Name, "(")], "_") {
			owned = owned || familyName.MatchString(word)
		}
		if count := countFamilyLiterals(function.Source, "--"); count > 0 && !owned {
			found[function.Name] = count
		}
	}
	requireFamilyLiteralsPinned(t, "SQL functions", sharedSQLFamilyLiterals, found)
}
