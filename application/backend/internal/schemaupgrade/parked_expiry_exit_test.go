package schemaupgrade

import (
	"strings"
	"testing"
)

const (
	parkedExpiryExitSlug = "_a_leg_parked_on_a_refused_expiry_proof_expires_once_it_holds"
	healthyScannerProofs = "52_absence_is_proven_only_by_a_healthy_scanner.up.sql"
)

// prove-reversible cannot see this: its up-one re-applies the exit before the dump.
func TestTheParkedExpiryExitRollbackRestoresTheLegGuardVerbatim(t *testing.T) {
	down := migrationBySlug(t, parkedExpiryExitSlug, "down")
	installed := migrationFunction(t, healthyScannerProofs, sweepLegTrigger, "\n$function$;")
	if restored := migrationFunction(t, down, sweepLegTrigger, "\n$function$;"); restored != installed {
		t.Errorf("the rollback does not restore the leg guard verbatim.\ninstalled:\n%s\n\nrestored:\n%s",
			installed, restored)
	}
}

// The guard is copied whole: only the parked leg's exit may change in it.
func TestTheParkedExpiryExitChangesTheLegGuardInTwoClausesOnly(t *testing.T) {
	installed := migrationFunction(t, healthyScannerProofs, sweepLegTrigger, "\n$function$;")
	replaced := migrationFunction(t, migrationBySlug(t, parkedExpiryExitSlug, "up"), sweepLegTrigger, "\n$function$;")
	for _, edit := range []struct{ old, new string }{
		{"       ) AND\n       NEW IS DISTINCT FROM OLD THEN\n",
			"       ) AND\n       NEW IS DISTINCT FROM OLD AND NOT (\n" +
				"           -- Parked by the expiry exit on a refused proof: it may still expire, under the proof below.\n" +
				"           OLD.status = 'operator_attention' AND\n" +
				"           OLD.attention_reason_code = 'expiry_proof_refused' AND\n" +
				"           NEW.status = 'expired_unsent'\n" +
				"       ) THEN\n"},
		{"        (OLD.status = 'settled' AND NEW.status = 'reorg_pending') OR\n",
			"        (OLD.status = 'operator_attention' AND NEW.status = 'expired_unsent') OR\n" +
				"        (OLD.status = 'settled' AND NEW.status = 'reorg_pending') OR\n"},
	} {
		if strings.Count(installed, edit.old) != 1 {
			t.Fatalf("the installed leg guard does not hold %q once", edit.old)
		}
		installed = strings.Replace(installed, edit.old, edit.new, 1)
	}
	if installed != replaced {
		t.Errorf("the leg guard changes more than the parked leg's exit:\n%s", replaced)
	}
}
