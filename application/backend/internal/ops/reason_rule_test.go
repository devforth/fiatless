package ops

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
)

// What a reader of the audit trail cannot see, or sees as a line the operator never wrote.
var unreadableReasons = map[string]string{
	"a line separator (Zl)":         "first\u2028second",
	"a paragraph separator (Zp)":    "first\u2029second",
	"only a braille blank":          "\u2800",
	"only a Hangul filler":          "\u3164",
	"only Hangul jamo fillers":      "\u115f\u1160\uffa0",
	"only a variation selector":     "\ufe0f",
	"only a grapheme joiner":        "\u034f",
	"an unassigned code point":      "x\u0378y",
	"a private-use character":       "x\ue000y",
	"a line break":                  "pay\nout",
	"a zero-width space":            "pay\u200bout",
	"a bidi override":               "pay \u202etuo\u202c",
	"blanks and a variation picker": "\u2800\ufe0f\u3164",
}

func TestTheReasonRuleRefusesWhatAReaderCannotSee(t *testing.T) {
	for name, text := range unreadableReasons {
		if printableText(text) {
			t.Errorf("the shared rule took %s (%q)", name, text)
		}
	}
	for name, text := range map[string]string{
		"words": "launch treasury", "200 letters of two bytes": strings.Repeat("\u044f", 200),
		"a mark on a letter": "cafe\u0301", "an emoji with its variation selector": "checked \u2714\ufe0f",
		"a no-break space between words": "pay\u00a0out", "one visible character": "x",
	} {
		if !printableText(text) {
			t.Errorf("the shared rule refused %s (%q)", name, text)
		}
	}
	// Characters, not bytes; settle-payout and fill-nonce-gap keep their 500.
	if printableText(strings.Repeat("r", 201)) ||
		!printableWithin(strings.Repeat("r", 500), 500) || printableWithin(strings.Repeat("r", 501), 500) {
		t.Error("a door's own limit does not bound its reason")
	}
	if printableWithin("pay \xff out", 500) {
		t.Error("the shared rule took text that is not UTF-8")
	}
}

// Every door whose operator and reason land on an audit row refuses both before it reads any row.
func TestEveryDoorKeepsTheSharedReasonRule(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	ctx := context.Background()
	id := uuid.New()
	doors := map[string]func(operator, reason string) error{
		"clear halt": func(operator, reason string) error {
			_, err := ClearHalt(ctx, db, ClearHaltRequest{NetworkID: id, ConsoleDoor: ConsoleDoor{Operator: operator,
				Reason: reason, ConsoleAuditEventID: id}})
			return err
		},
		"resolve case": func(operator, reason string) error {
			_, err := ResolveCase(ctx, db, ResolveCaseRequest{CaseID: id, Outcome: "resolved",
				Code: "confirmed_on_chain", Operator: operator, Reason: reason})
			return err
		},
		"supersede-reorg-case": func(operator, reason string) error {
			_, err := SupersedeReorgCase(ctx, db, SupersedeReorgCaseRequest{CaseID: id, Operator: operator,
				Reason: reason})
			return err
		},
		"settle-payout": func(operator, reason string) error {
			_, err := RuleSettlement(ctx, db, RuleSettlementRequest{WithdrawalID: id, Outcome: "delivered",
				Operator: operator, Reason: reason})
			return err
		},
		"fail payout": func(operator, reason string) error {
			_, err := FailPayout(ctx, db, FailPayoutRequest{WithdrawalID: id, Operator: operator, Reason: reason})
			return err
		},
		"fail-spent-payout": func(operator, reason string) error {
			_, err := FailSpentPayout(ctx, db, FailSpentPayoutRequest{WithdrawalID: id, SpenderIsNotThisPayout: true,
				Operator: operator, Reason: reason})
			return err
		},
		"settle-spent-payout": func(operator, reason string) error {
			_, err := SettleSpentPayout(ctx, db, SettleSpentPayoutRequest{WithdrawalID: id, SpenderIsThisPayout: true,
				Operator: operator, Reason: reason})
			return err
		},
		"fill-nonce-gap": func(operator, reason string) error {
			_, err := RequestNonceGapFill(ctx, db, NonceGapFillRequest{WithdrawalID: id, Nonce: 1,
				Operator: operator, Reason: reason})
			return err
		},
		"resolve arrival": func(operator, reason string) error {
			_, _, err := ResolveArrival(ctx, db, ResolveArrivalRequest{IncidentID: id, Outcome: ArrivalDismiss,
				ExpectedAmount: "1", Review: "0123456789abcdef", Operator: operator, Reason: reason})
			return err
		},
		"payment arrivals": func(operator, reason string) error {
			_, _, err := ResolvePaymentArrivals(ctx, db, ResolvePaymentArrivalsRequest{TransactionID: id,
				ChainAssetID: id, Outcome: ArrivalDismiss, ExpectedIncidents: 1, ExpectedAmount: "1",
				Review: "0123456789abcdef", Operator: operator, Reason: reason})
			return err
		},
		"console payment arrivals": func(operator, reason string) error {
			_, _, err := ResolvePaymentArrivals(ctx, db, ResolvePaymentArrivalsRequest{TransactionID: id,
				ChainAssetID: id, Outcome: ArrivalAccept, ExpectedIncidents: 1, ExpectedAmount: "1",
				Review: "0123456789abcdef", Operator: operator, Reason: reason, ConsoleAuditEventID: id})
			return err
		},
		"admit asset": func(operator, reason string) error {
			_, err := AdmitAsset(ctx, db, AdmitAssetRequest{BlockchainID: id, Standard: models.AssetStandardEVMERC20,
				Contract: "0x00000000000000000000000000000000000000be", Decimals: 6, Coin: "usdt",
				Operator: operator, Reason: reason})
			return err
		},
		"approve-xrpl-issuer": func(operator, reason string) error {
			return ApproveXRPLIssuer(ctx, db, ApproveXRPLIssuerRequest{BlockchainID: id,
				Issuer: "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh", Operator: operator, Reason: reason})
		},
		"enable asset": func(operator, reason string) error {
			_, err := EnableAsset(ctx, db, EnableAssetRequest{BlockchainID: id, ChainAssetID: id, Deposit: true,
				Operator: operator, Reason: reason, VerificationSource: "the issuer's page"})
			return err
		},
		"enable asset, verified by": func(operator, reason string) error {
			_, err := EnableAsset(ctx, db, EnableAssetRequest{BlockchainID: id, ChainAssetID: id, Deposit: true,
				Operator: operator, Reason: "listed for the launch", VerificationSource: reason})
			return err
		},
		"asset capability": func(operator, reason string) error {
			_, err := SetAssetCapability(ctx, db, SetAssetCapabilityRequest{ChainAssetID: id,
				Capability: CapabilityDeposit, Enabled: true, ConsoleDoor: ConsoleDoor{Operator: operator, Reason: reason,
					ConsoleAuditEventID: id}})
			return err
		},
		"release a repeated payout": func(operator, reason string) error {
			_, err := ReleaseRepeatedPayout(ctx, db, ReleaseRepeatedPayoutRequest{WithdrawalID: id,
				ConsoleDoor: ConsoleDoor{Operator: operator, Reason: reason, ConsoleAuditEventID: id}})
			return err
		},
		"set sweep policy": func(operator, reason string) error {
			_, err := SetSweepPolicy(ctx, db, SetSweepPolicyRequest{ChainAssetID: id, MinimumSweepAmount: "1",
				RetainAmount: "0", Operator: operator, Reason: reason},
				func(_ string, _ models.AssetStandard, _ *int, minimum, retain string) (string, string, error) {
					return minimum, retain, nil
				})
			return err
		},
		"remove sweep policy": func(operator, reason string) error {
			_, err := RemoveSweepPolicy(ctx, db, RemoveSweepPolicyRequest{ChainAssetID: id, Operator: operator,
				Reason: reason})
			return err
		},
		"history-resume": func(operator, reason string) error {
			_, err := ResumeWalletHistory(ctx, db, ResumeHistoryRequest{DepositWalletID: id, Operator: operator,
				Reason: reason})
			return err
		},
		"console count": func(operator, reason string) error {
			_, err := CountTreasury(ctx, db, CountRequest{ChainAssetID: id, Position: 1,
				ExpectedGap: "0", Reason: reason, ConsoleAuditEventID: id, Operator: operator}, treasurycustody.Paths{})
			return err
		},
		"console deposit gap credit": func(operator, reason string) error {
			_, _, err := CreditDepositGap(ctx, db, CreditDepositGapRequest{IncidentID: id, ExpectedDelta: "1",
				Reason: reason, ConsoleAuditEventID: id, Operator: operator})
			return err
		},
		"console consumed payout": func(operator, reason string) error {
			_, err := FailConsumedPayout(ctx, db, FailConsumedPayoutRequest{WithdrawalID: id, Reason: reason,
				ConsumerIsNotThisPayout: true, ConsoleAuditEventID: id, Operator: operator})
			return err
		},
		// A point the database's clock has not reached is refused after the rule, so no recovery opens.
		"recovery-begin": func(operator, reason string) error {
			_, err := BeginRecovery(ctx, db, BeginRecoveryRequest{RecoveryPoint: time.Now().Add(24 * time.Hour),
				Operator: operator, Reason: reason})
			return err
		},
		"recovery-match-payout": func(operator, reason string) error {
			_, err := MatchRecoveredPayout(ctx, db, MatchRecoveredPayoutRequest{WithdrawalID: id, TxHash: "0x01",
				Operator: operator, Reason: reason})
			return err
		},
		"recovery-record-outflow": func(operator, reason string) error {
			_, err := RecordRecoveredOutflow(ctx, db, RecordRecoveredOutflowRequest{BlockchainID: id, TxHash: "0x01",
				Operator: operator, Reason: reason})
			return err
		},
		"recovery-index-floor": func(operator, reason string) error {
			_, err := SetRecoveryIndexFloor(ctx, db, SetRecoveryIndexFloorRequest{BlockchainID: id, Index: 1,
				Operator: operator, Reason: reason})
			return err
		},
		"recovery-accept": func(operator, reason string) error {
			_, _, err := AcceptRecovery(ctx, db, AcceptRecoveryRequest{Operator: operator, Reason: reason})
			return err
		},
		"reverse-gap-credit": func(operator, reason string) error {
			_, _, err := ReverseGapCredit(ctx, db, ReverseGapCreditRequest{IncidentID: id, CreditID: uuid.New(),
				Amount: "1", Operator: operator, Reason: reason})
			return err
		},
		// Holding shares the rule and the function.
		"release payout sends": func(operator, reason string) error {
			_, err := SetPayoutSends(ctx, db, PayoutSendHoldRequest{ConsoleDoor: ConsoleDoor{Operator: operator,
				Reason: reason, ConsoleAuditEventID: id}})
			return err
		},
		// Its rule sits in the terminal's runner, its only way in.
		"reanchor": func(operator, reason string) error {
			return Run(ctx, db, Dependencies{}, io.Discard, []string{"reanchor", "-network", id.String(), "-anchor", "1",
				"-archive", "https://archive.invalid", "-operator", operator, "-reason", reason})
		},
		"evm-untraceable-pass": func(operator, reason string) error {
			return Run(ctx, db, Dependencies{}, io.Discard, []string{"evm-untraceable-pass", "-network", id.String(),
				"-tx", "0x" + strings.Repeat("ab", 32), "-archive", "https://archive.invalid", "-operator", operator,
				"-reason", reason})
		},
	}
	refused := func(err error) bool { return err != nil && strings.Contains(err.Error(), "printable characters") }
	for door, call := range doors {
		// A valid pair reaches the rows the request names, so a refusal below is the rule's.
		if err := call("oncall", "checked on the explorer"); refused(err) {
			t.Fatalf("%s refused a printable operator and reason: %v", door, err)
		}
		for name, text := range unreadableReasons {
			if err := call("oncall", text); !refused(err) {
				t.Errorf("%s took %s as its reason: %v", door, name, err)
			}
			if err := call(text, "checked on the explorer"); !refused(err) {
				t.Errorf("%s took %s as its operator: %v", door, name, err)
			}
		}
	}
	var audits int64
	if err := db.Raw(`SELECT count(*) FROM audit_events`).Scan(&audits).Error; err != nil || audits != 0 {
		t.Fatalf("the refused doors wrote %d audit rows (%v)", audits, err)
	}
}

// As the merchant API, a refusal quotes at most 100 characters of what the caller sent.
func TestARefusalQuotesAtMostAHundredCharactersOfTheRequest(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	ctx := context.Background()
	long := strings.Repeat("e", 512<<10)
	_, coin := resolveCoin(ctx, db, long)
	_, outcome := ResolveCase(ctx, db, ResolveCaseRequest{CaseID: uuid.New(), Outcome: long, Code: "c",
		Operator: "operator:console", Reason: "r"})
	_, provider := SetCoinRateSources(ctx, db, SetCoinRateSourcesRequest{CoinID: uuid.New(),
		RateSources: map[string]string{long: "X"}, Operator: "operator:console", Reason: "r"})
	for name, err := range map[string]error{"an unknown coin": coin, "a case outcome": outcome, "a rate provider": provider} {
		if err == nil || !strings.Contains(err.Error(), `"`+long[:100]+`"`) || len(err.Error()) > 300 {
			t.Errorf("%s: %.300v, want the value quoted to its first 100 characters", name, err)
		}
	}
}
