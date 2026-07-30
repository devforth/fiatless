package xrpl

import (
	"reflect"
	"testing"
)

// TestDiscoveryCarriesNoMoneyValue keeps indexer discovery PROVISIONAL by making
// it structurally incapable of being anything else.
//
// # What the split is
//
// account_tx answers one question: which ledgers has this account appeared in,
// inside one closed range. The node then supplies what those ledgers contain,
// through the live scanner's own decode path — so history and live agree by
// construction rather than by comparison. An index that lies about an amount
// cannot be believed here because it is never asked for one.
//
// # Why a type test rather than a behaviour test
//
// The other families pin this with fixtures that feed the adapter a lying index
// and assert the node's values win. Here there is nothing to lie WITH: the page
// carries positions and paging state, and a money value has nowhere to sit.
//
// That is the stronger guarantee, but it is one edit away from being lost. A
// field added here in good faith — "the index already told us the amount, why
// re-read it" — would make fabrication expressible, and every existing test
// would still pass because none of them would use it. This fails instead, and
// the failure explains what to do.
func TestDiscoveryCarriesNoMoneyValue(t *testing.T) {
	assertOnlyPositionAndPagingFields(t, reflect.TypeOf(DiscoveryPage{}), map[string]bool{
		"Ledgers": true, "Marker": true, "SearchedMin": true, "SearchedMax": true,
	})
}

// assertOnlyPositionAndPagingFields fails when a discovery type grows a field
// the allowlist does not name.
func assertOnlyPositionAndPagingFields(
	t *testing.T, discovered reflect.Type, allowed map[string]bool,
) {
	t.Helper()
	for index := 0; index < discovered.NumField(); index++ {
		name := discovered.Field(index).Name
		if !allowed[name] {
			t.Errorf("%s grew a field %q. Discovery answers WHICH transactions exist; "+
				"the node answers what they contain. A field here that carries an "+
				"amount, address, status, fee or timestamp makes a lying index able "+
				"to reach money state, and no existing test would notice because "+
				"none of them would read it. Take the value from the node instead, "+
				"or add it to this allowlist with the reason it cannot be money.",
				discovered.Name(), name)
		}
	}
	if discovered.NumField() != len(allowed) {
		t.Errorf("%s has %d fields but the allowlist names %d; a removed field "+
			"leaves this guard asserting less than it claims",
			discovered.Name(), discovered.NumField(), len(allowed))
	}
}
