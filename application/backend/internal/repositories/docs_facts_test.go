package repositories

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/config"
	"fiatless/internal/models"
	"fiatless/internal/outbound"
	"fiatless/internal/testutil"
	"fiatless/internal/webhooks"

	"gorm.io/gorm"
)

var updateDocsFacts = flag.Bool("update", false, "rewrite api/facts.json from the code")

const docsFactsPath = "../../api/facts.json"

// The numbers and lifecycles the docs site prints, the keys its {{ facts.<key> }}, and the codes the console describes.
type docsFacts struct {
	WebhookTimeoutS         int    `json:"webhook_timeout_s"`
	WebhookMaxAttempts      int    `json:"webhook_max_attempts"`
	WebhookFirstRetryS      int    `json:"webhook_first_retry_s"`
	WebhookLastAttemptAfter string `json:"webhook_last_attempt_after"`
	WebhookConcurrency      int    `json:"webhook_concurrency"`
	WebhookReplayDays       int    `json:"webhook_replay_days"`
	WebhookHeaderKiB        int    `json:"webhook_response_header_kib"`
	WebhookEndpointLimit    int    `json:"webhook_endpoint_limit"`
	// What an endpoint may choose, in the catalog's order; the console's event picker reads it.
	WebhookEventTypes     []string    `json:"webhook_event_types"`
	IdempotencyTTLH       int         `json:"idempotency_ttl_h"`
	WalletTransitions     [][2]string `json:"wallet_transitions"`
	WalletFinal           []string    `json:"wallet_final"`
	WithdrawalTransitions [][2]string `json:"withdrawal_transitions"`
	WithdrawalFinal       []string    `json:"withdrawal_final"`
	// A queued payout's last_error while it waits, not fails: custom/withdrawalState.ts WAITING says why for each.
	PayoutWaitingCodes []string `json:"payout_waiting_codes"`
}

func TestDocsFactsMatchTheCode(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

	attempts, err := docsDeliveryMaxAttempts(db)
	if err != nil {
		t.Fatal(err)
	}
	limit, err := docsWebhookEndpointQuota(db)
	if err != nil {
		t.Fatal(err)
	}
	if limit != maxWebhookEndpoints {
		t.Fatalf("the quota trigger allows %d active endpoints, the refusal says %d", limit, maxWebhookEndpoints)
	}
	// The worker waits RetryDelay(n) after failed attempt n, so the last attempt follows attempts-1 waits.
	var lastAttempt time.Duration
	for attempt := 1; attempt < attempts; attempt++ {
		lastAttempt += webhooks.RetryDelay(attempt)
	}
	walletTransitions, walletFinal, err := docsTriggerLifecycle(db, "deposit_wallets", "deposit_wallets_identity_guard")
	if err != nil {
		t.Fatal(err)
	}
	withdrawalTransitions, withdrawalFinal, err := docsTriggerLifecycle(db, "withdrawals", "withdrawals_identity_lifecycle_guard")
	if err != nil {
		t.Fatal(err)
	}
	// What withdrawalWaitingReason reads from last_error, and the EVM lane's nonce drift, stamped as its reason's word.
	waiting := append([]string{models.WithdrawalHeldBackReserve, models.WithdrawalHeldBackRentExempt,
		models.WithdrawalHeldBackFunds, outbound.AccountFrozenCode, string(models.WithdrawalWaitingTreasuryNonceDrift)},
		networkBackPressureCodes...)
	sort.Strings(waiting)

	computed, err := json.MarshalIndent(docsFacts{
		WebhookTimeoutS:         int(config.WebhookRequestTimeout / time.Second),
		WebhookMaxAttempts:      attempts,
		WebhookFirstRetryS:      int(webhooks.RetryDelay(1) / time.Second),
		WebhookLastAttemptAfter: fmt.Sprintf("%d h %d min", int(lastAttempt.Hours()), int(lastAttempt.Minutes())%60),
		WebhookConcurrency:      webhooks.EndpointConcurrency,
		WebhookReplayDays:       int(webhooks.ReplayWindow / (24 * time.Hour)),
		WebhookHeaderKiB:        webhooks.MaxResponseHeaderBytes >> 10,
		WebhookEndpointLimit:    limit,
		WebhookEventTypes:       webhooks.EventTypes,
		IdempotencyTTLH:         int(idempotencyTTL / time.Hour),
		WalletTransitions:       walletTransitions,
		WalletFinal:             walletFinal,
		WithdrawalTransitions:   withdrawalTransitions,
		WithdrawalFinal:         withdrawalFinal,
		PayoutWaitingCodes:      waiting,
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	computed = append(computed, '\n')

	if *updateDocsFacts {
		if err := os.WriteFile(docsFactsPath, computed, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	committed, err := os.ReadFile(docsFactsPath)
	if err != nil {
		t.Fatalf("read %s: %v", docsFactsPath, err)
	}
	if err := compareDocsFacts(committed, computed); err != nil {
		t.Fatal(err)
	}
}

func TestDocsFactsRefuseWhatTheyCannotRead(t *testing.T) {
	t.Parallel()
	facts, err := json.Marshal(docsFacts{WebhookMaxAttempts: 12, WalletFinal: []string{"active"}})
	if err != nil {
		t.Fatal(err)
	}
	stale := bytes.Replace(facts, []byte(`"webhook_max_attempts":12`), []byte(`"webhook_max_attempts":11`), 1)
	if bytes.Equal(stale, facts) {
		t.Fatal("the fixture edit matched nothing")
	}
	if err := compareDocsFacts(stale, facts); err == nil || !strings.Contains(err.Error(), "on [webhook_max_attempts]") {
		t.Fatalf("a stale facts file was not named as stale on webhook_max_attempts: %v", err)
	}
	if err := compareDocsFacts(facts, facts); err != nil {
		t.Fatalf("an equal facts file was refused: %v", err)
	}

	for name, tc := range map[string]struct{ definition, want string }{
		"no guard block": {`BEGIN IF OLD.status = 'failed' THEN RAISE EXCEPTION 'x'; END IF; END`,
			"no status transition block"},
		"a guard with no arms": {`IF NEW.status IS DISTINCT FROM OLD.status AND NOT (NEW.status = 'queued') THEN`,
			"zero status transitions"},
		"an arm the parser cannot read": {`IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
			(OLD.status = 'a' AND NEW.status = 'b') OR (OLD.status IN ('b') AND NEW.status = 'c')) THEN`,
			"parsed 1 of the 2 OLD.status arms"},
		"a lifecycle with no end": {`IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
			(OLD.status = 'a' AND NEW.status = 'b') OR (OLD.status = 'b' AND NEW.status IN ('a'))) THEN`,
			"no final state"},
	} {
		if _, _, err := parseDocsLifecycle(tc.definition); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want one naming %q", name, err, tc.want)
		}
	}

	db := testutil.NewPostgresDB(t)
	if _, _, err := docsTriggerLifecycle(db, "withdrawals", "withdrawals_status_guard"); err == nil ||
		!strings.Contains(err.Error(), "no trigger withdrawals_status_guard on withdrawals") {
		t.Errorf("a missing trigger: error = %v, want it named", err)
	}
	for statement, want := range map[string]string{
		"ALTER TABLE webhook_deliveries ALTER COLUMN max_attempts SET DEFAULT 0": `default is "0", want a positive integer`,
		"ALTER TABLE webhook_deliveries ALTER COLUMN max_attempts DROP DEFAULT":  `default is "", want a positive integer`,
	} {
		testutil.MustExec(t, db, statement)
		if _, err := docsDeliveryMaxAttempts(db); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("after %s: error = %v, want one containing %q", statement, err, want)
		}
	}
}

// The column default, since every delivery row takes it (replays copy their source's).
func docsDeliveryMaxAttempts(db *gorm.DB) (int, error) {
	var maxAttempts string
	if err := db.Raw(`
		SELECT pg_get_expr(def.adbin, def.adrelid)
		  FROM pg_catalog.pg_attrdef AS def
		  JOIN pg_catalog.pg_attribute AS att
		    ON att.attrelid = def.adrelid AND att.attnum = def.adnum
		 WHERE def.adrelid = 'public.webhook_deliveries'::regclass
		   AND att.attname = 'max_attempts'
	`).Scan(&maxAttempts).Error; err != nil {
		return 0, fmt.Errorf("read the delivery attempt default: %w", err)
	}
	attempts, err := strconv.Atoi(maxAttempts)
	if err != nil || attempts < 1 {
		return 0, fmt.Errorf("webhook_deliveries.max_attempts default is %q, want a positive integer", maxAttempts)
	}
	return attempts, nil
}

// The quota trigger's constant, the authority on how many endpoints may be active.
func docsWebhookEndpointQuota(db *gorm.DB) (int, error) {
	var definition string
	if err := db.Raw(`SELECT pg_get_functiondef('public.enforce_webhook_endpoint_quota()'::regprocedure)`).
		Scan(&definition).Error; err != nil {
		return 0, fmt.Errorf("read the webhook endpoint quota trigger: %w", err)
	}
	match := regexp.MustCompile(`quota CONSTANT INTEGER := ([0-9]+);`).FindStringSubmatch(definition)
	if match == nil {
		return 0, errors.New("the webhook endpoint quota trigger states no quota constant")
	}
	return strconv.Atoi(match[1])
}

func docsTriggerLifecycle(db *gorm.DB, table, trigger string) ([][2]string, []string, error) {
	// Through the trigger, not the function name: CREATE OR REPLACE hides which definition is live.
	var definitions []string
	if err := db.Raw(`
		SELECT pg_get_functiondef(trg.tgfoid)
		  FROM pg_catalog.pg_trigger AS trg
		 WHERE trg.tgrelid = ?::regclass AND trg.tgname = ? AND NOT trg.tgisinternal
	`, "public."+table, trigger).Scan(&definitions).Error; err != nil {
		return nil, nil, fmt.Errorf("read trigger %s on %s: %w", trigger, table, err)
	}
	if len(definitions) != 1 {
		return nil, nil, fmt.Errorf("no trigger %s on %s", trigger, table)
	}
	transitions, final, err := parseDocsLifecycle(definitions[0])
	if err != nil {
		return nil, nil, fmt.Errorf("trigger %s on %s: %w", trigger, table, err)
	}
	return transitions, final, nil
}

var (
	docsStatusGuard  = regexp.MustCompile(`NEW\.status\s+IS\s+DISTINCT\s+FROM\s+OLD\.status\s+AND\s+NOT\s*\(`)
	docsStatusArm    = regexp.MustCompile(`OLD\.status\s*=\s*'(\w+)'\s+AND\s+NEW\.status\s*(?:IN\s*\(([^)]*)\)|=\s*'(\w+)')`)
	docsOldStatus    = regexp.MustCompile(`OLD\.status\b`)
	docsQuotedStatus = regexp.MustCompile(`'(\w+)'`)
	docsSQLRemark    = regexp.MustCompile(`--[^\n]*`)
)

// Every arm of the guard's NOT (...) is one allowed move; a final state is one no arm leaves.
func parseDocsLifecycle(definition string) ([][2]string, []string, error) {
	body := docsSQLRemark.ReplaceAllString(definition, "")
	open := docsStatusGuard.FindStringIndex(body)
	if open == nil {
		return nil, nil, errors.New("no status transition block (NEW.status IS DISTINCT FROM OLD.status AND NOT (...))")
	}
	depth, end := 1, -1
	for i := open[1]; i < len(body) && end < 0; i++ {
		switch body[i] {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				end = i
			}
		}
	}
	if end < 0 {
		return nil, nil, errors.New("the status transition block never closes")
	}
	block := body[open[1]:end]
	arms := docsStatusArm.FindAllStringSubmatch(block, -1)
	if len(arms) == 0 {
		return nil, nil, errors.New("zero status transitions parsed")
	}
	// A partial parse would publish a lifecycle with moves missing.
	if all := len(docsOldStatus.FindAllStringIndex(block, -1)); all != len(arms) {
		return nil, nil, fmt.Errorf("parsed %d of the %d OLD.status arms; teach docsStatusArm the new shape", len(arms), all)
	}
	seen := map[[2]string]bool{}
	for _, arm := range arms {
		targets := []string{arm[3]}
		if arm[3] == "" {
			targets = targets[:0]
			for _, quoted := range docsQuotedStatus.FindAllStringSubmatch(arm[2], -1) {
				targets = append(targets, quoted[1])
			}
		}
		for _, target := range targets {
			seen[[2]string{arm[1], target}] = true
		}
	}
	transitions := make([][2]string, 0, len(seen))
	leaves := map[string]bool{}
	for pair := range seen {
		transitions = append(transitions, pair)
		leaves[pair[0]] = true
	}
	sort.Slice(transitions, func(i, j int) bool {
		return transitions[i][0]+" "+transitions[i][1] < transitions[j][0]+" "+transitions[j][1]
	})
	finalSet := map[string]bool{}
	for _, pair := range transitions {
		if !leaves[pair[1]] {
			finalSet[pair[1]] = true
		}
	}
	if len(finalSet) == 0 {
		return nil, nil, errors.New("no final state: every status has a way out")
	}
	final := make([]string, 0, len(finalSet))
	for state := range finalSet {
		final = append(final, state)
	}
	sort.Strings(final)
	return transitions, final, nil
}

func compareDocsFacts(committed, computed []byte) error {
	if bytes.Equal(committed, computed) {
		return nil
	}
	var was, now map[string]any
	_ = json.Unmarshal(committed, &was) // an unreadable file reports every key as stale
	if err := json.Unmarshal(computed, &now); err != nil {
		return err
	}
	var stale []string
	for key := range now {
		if !reflect.DeepEqual(was[key], now[key]) {
			stale = append(stale, key)
		}
	}
	for key := range was {
		if _, ok := now[key]; !ok {
			stale = append(stale, key)
		}
	}
	sort.Strings(stale)
	return fmt.Errorf("%s disagrees with the code on %v; rerun this test with -update:\n%s",
		docsFactsPath, stale, computed)
}
