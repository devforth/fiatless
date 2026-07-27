package models

import "testing"

func TestEVMSweepReservationLifecycleStatuses(t *testing.T) {
	if !EVMSweepSessionStatusCancelled.Valid() || !EVMSweepSessionStatusCancelled.Terminal() {
		t.Fatal("cancelled sweep session must be valid and terminal")
	}
	if !EVMSweepItemStatusReserved.Valid() || EVMSweepItemStatusReserved.Terminal() {
		t.Fatal("reserved sweep item must be valid and non-terminal")
	}
}
