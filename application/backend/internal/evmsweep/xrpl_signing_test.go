package evmsweep

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/xrploutbound"
	xrplwallet "fiatless/pkg/blockchains/xrpl/wallet"

	binarycodec "github.com/Peersyst/xrpl-go/binary-codec"
	xrpl_wallet "github.com/Peersyst/xrpl-go/xrpl/wallet"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
)

// Hands back bytes for something other than what it was asked to sign.
type lyingXRPLSigner struct {
	address string
	calls   int
	sign    func(payment map[string]any) (string, string, error)
}

func (s *lyingXRPLSigner) Address() string { return s.address }

func (s *lyingXRPLSigner) Sign(payment map[string]any) (string, string, error) {
	s.calls++
	return s.sign(payment)
}

type lyingXRPLResolver struct{ signer xrploutbound.Signer }

func (r lyingXRPLResolver) ResolveXRPLSourceSigner(
	context.Context, SourceSignerIdentity,
) (ResolvedXRPLSourceSigner, error) {
	return NewResolvedXRPLSourceSigner(r.signer, "local://fiatless-test/xrpl/sweep", "version-1")
}

// Unlike KeySigner, the bare SDK wallet signs for any Account: what a lying signer would do.
func strangerXRPLWallet(t *testing.T) *xrpl_wallet.Wallet {
	t.Helper()
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	master, err := hdkeychain.NewMaster(seed, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	return xrplwallet.FromBip32Key(master)
}

type xrplPaymentSigner interface {
	Sign(map[string]any) (string, string, error)
}

type xrplSweepLie struct {
	refusal string
	sign    func(payment map[string]any) (string, string, error)
}

// One lie per field the consolidation's bytes carry, each signed by a real key.
func xrplSweepLies(t *testing.T, deposit xrplPaymentSigner) []xrplSweepLie {
	t.Helper()
	stranger := strangerXRPLWallet(t)
	elsewhere := string(stranger.ClassicAddress)
	edited := func(key xrplPaymentSigner, edit func(map[string]any)) func(map[string]any) (string, string, error) {
		return func(payment map[string]any) (string, string, error) {
			lie := maps.Clone(payment)
			edit(lie)
			return key.Sign(lie)
		}
	}
	set := func(field string, value func(any) any) func(map[string]any) {
		return func(payment map[string]any) { payment[field] = value(payment[field]) }
	}
	to := func(value any) func(any) any { return func(any) any { return value } }
	oneMoreDrop := func(drops any) any {
		value, _ := strconv.ParseInt(drops.(string), 10, 64)
		return strconv.FormatInt(value+1, 10)
	}
	oneMore := func(number any) any { return number.(uint32) + 1 }
	return []xrplSweepLie{
		{"differ in Account", edited(stranger, set("Account", to(elsewhere)))},
		{"differ in Destination", edited(deposit, set("Destination", to(elsewhere)))},
		{"differ in DestinationTag", edited(deposit, set("DestinationTag", to(uint32(7))))},
		{"differ in Amount", edited(deposit, set("Amount", oneMoreDrop))},
		{"differ in Fee", edited(deposit, set("Fee", oneMoreDrop))},
		{"differ in Sequence", edited(deposit, set("Sequence", oneMore))},
		{"differ in LastLedgerSequence", edited(deposit, set("LastLedgerSequence", oneMore))},
		{"differ in TransactionType", edited(deposit, set("TransactionType", to("CheckCreate")))},
		{"differ in Flags", edited(deposit, set("Flags", to(uint32(0x00020000))))},
		{"differ in SendMax", edited(deposit, set("SendMax", func(any) any { return "1" }))},
		// Edited in place, as an autofilling signer would: the lane must not check the map it handed over.
		{"differ in Destination", func(payment map[string]any) (string, string, error) {
			payment["Destination"] = elsewhere
			return deposit.Sign(payment)
		}},
		{"SigningPubKey is not the key", edited(stranger, func(map[string]any) {})},
		{"TxnSignature does not verify", func(payment map[string]any) (string, string, error) {
			return forgedXRPLSignature(t, deposit, payment)
		}},
	}
}

// Honest bytes whose signature is altered in its last digit, reported under their true hash.
func forgedXRPLSignature(
	t *testing.T, key xrplPaymentSigner, payment map[string]any,
) (string, string, error) {
	t.Helper()
	blob, _, err := key.Sign(payment)
	if err != nil {
		return "", "", err
	}
	fields, err := binarycodec.Decode(blob)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	signature := fields["TxnSignature"].(string)
	last := "1"
	if strings.HasSuffix(signature, "1") {
		last = "2"
	}
	fields["TxnSignature"] = signature[:len(signature)-1] + last
	forged, err := binarycodec.Encode(fields)
	if err != nil {
		t.Fatalf("re-encode the forged signature: %v", err)
	}
	hash, err := xrploutbound.HashSignedBlob(mustDecodeHex(t, forged))
	if err != nil {
		t.Fatalf("hash the forged bytes: %v", err)
	}
	return forged, strings.ToUpper(strings.TrimPrefix(hash, "0x")), nil
}

func mustDecodeHex(t *testing.T, blob string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(blob)
	if err != nil {
		t.Fatalf("the blob is not hex: %v", err)
	}
	return raw
}

// Before the bytes are persisted: each lie is refused after signing and leaves no intent behind.
func TestAnXRPConsolidationRefusesSignedBytesThatAreNotItsPlan(t *testing.T) {
	t.Parallel()
	fixture := newXRPLSweepFixture(t)
	ctx := context.Background()
	fixture.enrol(t)
	if err := fixture.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
	lease, err := fixture.executions.ClaimPreparation(
		ctx, xrplSweepFixtureOwner, 2*time.Minute, []uuid.UUID{fixture.blockchainID},
	)
	if err != nil || lease == nil {
		t.Fatalf("claim the XRP consolidation for signing: lease=%v err=%v", lease, err)
	}

	for _, lie := range xrplSweepLies(t, fixture.deposit.signer) {
		signer := &lyingXRPLSigner{address: fixture.deposit.address, sign: lie.sign}
		executions, err := NewXRPLExecutionStore(
			fixture.db, fixture.executions.policies, lyingXRPLResolver{signer},
		)
		if err != nil {
			t.Fatal(err)
		}
		_, err = executions.PrepareXRPLSignedAttempt(ctx, *lease, fixture.planning)
		if !errors.Is(err, ErrExecutionSigning) || signer.calls != 1 {
			t.Fatalf("a lie that should be refused with %q: %v after %d signings, want one",
				lie.refusal, err, signer.calls)
		}
		if got := fixture.scalar(t, `
			SELECT count(*) FROM evm_sweep_signed_transaction_intents
			 WHERE blockchain_id = ?`, fixture.blockchainID); got != 0 {
			t.Fatalf("the lie refused with %q was persisted as %d intents", lie.refusal, got)
		}
	}

	// The same lease then signs, so every refusal above was the bytes, not a wedged execution.
	attempt, err := fixture.executions.PrepareXRPLSignedAttempt(ctx, *lease, fixture.planning)
	if err != nil || attempt == nil {
		t.Fatalf("the planned consolidation was refused: %v", err)
	}
}

// What a replay or a rebroadcast reads back; bytes an older build persisted unchecked must still match the plan.
func xrplPersistedState(
	t *testing.T, blob string, source string, plan *models.EVMSweepNativePlan,
	sequence, lastLedger int64,
) sweepBroadcastState {
	t.Helper()
	wire := mustDecodeHex(t, blob)
	hash, err := xrploutbound.HashSignedBlob(wire)
	if err != nil {
		t.Fatalf("hash the persisted bytes: %v", err)
	}
	digest := sha256.Sum256(wire)
	state := sweepBroadcastState{}
	state.Intent.Serializer = xrplSweepSerializer
	state.Intent.TxHash = hash
	state.Intent.WireBytes = wire
	state.Intent.Digest = digest[:]
	state.Intent.KeyReference = "local://fiatless-test/xrpl/sweep"
	state.Intent.KeyVersion = "version-1"
	state.Intent.XRPLSource = &source
	state.Intent.XRPLSequence = &sequence
	state.Intent.XRPLLastLedger = &lastLedger
	state.Intent.NonEVMIdentity = map[string]any{
		"kind": "xrpl_sweep_payment", "from_address": source,
		"account_sequence": float64(sequence), "last_ledger_sequence": float64(lastLedger),
	}
	state.Evidence = executionPlanEvidence{nativePlan: plan}
	return state
}

func TestPersistedXRPLSweepBytesAreDecodedAgainstTheirPlan(t *testing.T) {
	t.Parallel()
	deposit, treasury := newXRPLSweepKey(t), newXRPLSweepKey(t)
	plan := &models.EVMSweepNativePlan{
		SourceAddress: deposit.address, DestinationAddress: treasury.address,
		AmountAtomic:     boundaryAtomic(strconv.FormatInt(xrplSweepAmountDrops, 10)),
		MaximumFeeAtomic: boundaryAtomic(strconv.FormatInt(xrplSweepFeeDrops, 10)),
	}
	planned := map[string]any{
		"TransactionType": "Payment", "Account": deposit.address,
		"Destination": treasury.address,
		"Amount":      strconv.FormatInt(xrplSweepAmountDrops, 10),
		"Fee":         strconv.FormatInt(xrplSweepFeeDrops, 10),
		"Sequence":    xrplSweepAccountSequence, "LastLedgerSequence": uint32(xrplSweepLastLedger),
	}
	identity := SourceSignerIdentity{SourceAddress: deposit.address}
	state := func(blob string) sweepBroadcastState {
		return xrplPersistedState(t, blob, deposit.address, plan,
			int64(xrplSweepAccountSequence), xrplSweepLastLedger)
	}

	honest, _, err := deposit.signer.Sign(planned)
	if err != nil {
		t.Fatalf("sign the planned consolidation: %v", err)
	}
	if err := verifyXRPLSweepBroadcastEvidence(state(honest), identity); err != nil {
		t.Fatalf("the planned consolidation's own bytes were refused: %v", err)
	}
	for _, lie := range xrplSweepLies(t, deposit.signer) {
		blob, _, err := lie.sign(maps.Clone(planned))
		if err != nil {
			t.Fatalf("sign the lie refused with %q: %v", lie.refusal, err)
		}
		err = verifyXRPLSweepBroadcastEvidence(state(blob), identity)
		if !errors.Is(err, ErrExecutionConflict) || !strings.Contains(err.Error(), lie.refusal) {
			t.Errorf("persisted, a lie that should be refused with %q: %v", lie.refusal, err)
		}
	}
}
