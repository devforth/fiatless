package xrploutbound

import "testing"

// TestEngineResultsAreClassifiedByWhatTheyProve.
//
// The classification used to be three arms: tes/terQUEUED and tec accepted, ter
// ambiguous, and EVERYTHING ELSE rejected. Rejected is the one outcome that
// requeues, and requeueing means re-signing — at a new sequence once the old
// window closes. So the old default said, of every code it had never heard of,
// "this transaction is not on chain and never will be" — a claim it could not
// support, about codes that mean the opposite.
//
// Two families were actively wrong:
//
//	tefALREADY   "the same exact transaction has already been applied". The old
//	             mapping requeued a withdrawal whose transaction was landing.
//	tel*         a LOCAL failure of one server. Another server may apply the very
//	             same bytes, so nothing is established at all.
//
// Each case below names what the code proves about the two questions that decide
// the money: was the sequence consumed, and can this transaction still be
// included.
func TestEngineResultsAreClassifiedByWhatTheyProve(t *testing.T) {
	cases := []struct {
		code   string
		want   SendOutcome
		reason string
	}{
		{"tesSUCCESS", SendAccepted, "provisionally applied; it is in a ledger unless it is replaced"},
		{"terQUEUED", SendAccepted, "held in the node's queue for a later ledger, so it is live"},
		{"tecUNFUNDED_PAYMENT", SendAccepted, "IN a validated ledger: sequence consumed, fee burned"},
		{"tecPATH_DRY", SendAccepted, "same — a tec is on chain and settlement must read its verdict"},
		{"tefALREADY", SendAmbiguous, "this exact transaction has already been applied"},
		{"tefPAST_SEQ", SendAmbiguous, "something consumed this sequence, possibly our own submit"},
		{"tefBAD_SIGNATURE", SendRejected, "never applied and can never apply, so re-signing is safe"},
		{"tefMAX_LEDGER", SendRejected, "its window passed unincluded; a fresh window may reuse the sequence"},
		{"temMALFORMED", SendRejected, "no server anywhere can apply it, so nothing landed"},
		{"temBAD_FEE", SendRejected, "malformed is malformed everywhere"},
		{"terRETRY", SendAmbiguous, "could apply successfully in a future ledger"},
		{"terPRE_SEQ", SendAmbiguous, "waiting for an earlier sequence; still includable"},
		{"telINSUF_FEE_P", SendAmbiguous, "a LOCAL fee opinion; another server may relay it"},
		{"telCAN_NOT_QUEUE", SendAmbiguous, "this server declined to queue it; that is not the network"},
		{"tesTOMORROW", SendAmbiguous, "an unrecognised code proves nothing"},
		{"", SendAmbiguous, "a node that answered with no result answered nothing"},
	}
	for _, testCase := range cases {
		if got := classifyEngineResult(testCase.code); got != testCase.want {
			t.Errorf("%s classified %s, want %s — %s",
				testCase.code, got, testCase.want, testCase.reason)
		}
	}
}

// TestOnlyARejectionMayRequeue states the invariant the table above serves.
//
// Requeue is the only outcome that re-signs, and a second signature over a
// transaction that may still be included is a second payment for one obligation.
// So the rejected set must contain nothing but codes that prove the transaction
// never applied — which is why tefALREADY and tefPAST_SEQ are excluded from a
// family that is otherwise final.
func TestOnlyARejectionMayRequeue(t *testing.T) {
	mayStillBeIncluded := []string{
		"tefALREADY", "tefPAST_SEQ", "terRETRY", "terFUNDS_SPENT",
		"telINSUF_FEE_P", "telLOCAL_ERROR", "tzzSOMETHING_NEW",
	}
	for _, code := range mayStillBeIncluded {
		if got := classifyEngineResult(code); got == SendRejected {
			t.Errorf("%s was rejected, which requeues and re-signs over a "+
				"transaction that may still land", code)
		}
	}
}
