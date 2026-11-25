package xrploutbound

import "testing"

func TestEngineResultsAreClassifiedByWhatTheyProve(t *testing.T) {
	t.Parallel()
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

func TestOnlyARejectionMayRequeue(t *testing.T) {
	t.Parallel()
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
