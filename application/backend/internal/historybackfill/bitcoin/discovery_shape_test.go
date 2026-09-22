package bitcoin

import (
	"reflect"
	"testing"
)

// Discovery types must have nowhere to carry money: the node supplies what a block contains.
func TestDiscoveryCarriesNoMoneyValue(t *testing.T) {
	assertOnlyPositionAndPagingFields(t, reflect.TypeOf(DiscoveryPage{}), map[string]bool{
		"Transactions": true, "Exhausted": true,
	})
	assertOnlyPositionAndPagingFields(t, reflect.TypeOf(DiscoveredTransaction{}), map[string]bool{
		"TxID": true, "Height": true, "Confirmed": true,
	})
}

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
