package models

import "testing"

// TestEVMSweepItemStatusAdmitsEverythingTheDatabaseWrites.
//
// Migration 71 introduced `settled`, which the database writes on every
// successful sweep. Valid() rejected it and Terminal() called it live, so Go's
// idea of the state machine and the schema's disagreed about the one status
// that makes sweeping repeatable. Enumerating the values here is what keeps the
// two definitions from drifting apart again.
func TestEVMSweepItemStatusAdmitsEverythingTheDatabaseWrites(t *testing.T) {
	terminal := map[EVMSweepItemStatus]bool{
		EVMSweepItemStatusQueued:    false,
		EVMSweepItemStatusReserved:  false,
		EVMSweepItemStatusSettled:   true,
		EVMSweepItemStatusSkipped:   true,
		EVMSweepItemStatusCancelled: true,
	}
	for status, wantTerminal := range terminal {
		if !status.Valid() {
			t.Fatalf("%q is written by the schema but Valid() refuses it", status)
		}
		if status.Terminal() != wantTerminal {
			t.Fatalf("%q Terminal() = %v, want %v", status, status.Terminal(), wantTerminal)
		}
	}
	if EVMSweepItemStatus("nonexistent").Valid() {
		t.Fatal("an unknown item status was accepted")
	}
}
