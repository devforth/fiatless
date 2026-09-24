package schemaupgrade

import (
	"strings"
	"testing"
)

const (
	payoutEventsVersion = "39_payout_events_have_one_shape"
	lifecycleGuard      = "FUNCTION public.protect_withdrawal_identity_and_lifecycle()\n RETURNS trigger"
)

// prove-reversible cannot see this: its up-one re-applies version 39 before the dump.
func TestVersionThirtyNinesDownRestoresWhatItReplacesVerbatim(t *testing.T) {
	for _, tc := range []struct{ installed, signature, end string }{
		{"8_functions_triggers_views_constraints_grants.up.sql",
			"FUNCTION public.append_withdrawal_lifecycle_event() RETURNS trigger", "\n$$;"},
		{"31_every_family_proves_its_withdrawal_absence.up.sql", lifecycleGuard, "\n$function$;"},
	} {
		installed := migrationFunction(t, tc.installed, tc.signature, tc.end)
		restored := migrationFunction(t, payoutEventsVersion+".down.sql", tc.signature, tc.end)
		if installed != restored {
			t.Errorf("version 39's down does not restore %s verbatim.\n%s installed:\n%s\n\nversion 39's down restores:\n%s",
				tc.signature, tc.installed, installed, restored)
		}
	}
}

// The guard is long and copied by hand: version 39 may change its cancelled arm and nothing else.
func TestVersionThirtyNineDropsOnlyTheCancelledArm(t *testing.T) {
	const was = "(OLD.status = 'queued' AND NEW.status IN ('signing', 'failed', 'cancelled')) OR"
	const now = "(OLD.status = 'queued' AND NEW.status IN ('signing', 'failed')) OR"
	thirtyOne := migrationFunction(t, "31_every_family_proves_its_withdrawal_absence.up.sql", lifecycleGuard, "\n$function$;")
	thirtyNine := migrationFunction(t, payoutEventsVersion+".up.sql", lifecycleGuard, "\n$function$;")
	if strings.Count(thirtyOne, was) != 1 || strings.Replace(thirtyOne, was, now, 1) != thirtyNine {
		t.Errorf("version 39's guard is not version 31's with only the cancelled arm dropped:\n%s", thirtyNine)
	}
}

func migrationFunction(t *testing.T, name, signature, end string) string {
	t.Helper()
	body := migrationText(t, name)
	start := strings.Index(body, signature)
	if start < 0 {
		t.Fatalf("%s: no %q", name, signature)
	}
	stop := strings.Index(body[start:], end)
	if stop < 0 {
		t.Fatalf("%s: the function after %q never closes", name, signature)
	}
	return body[start : start+stop+len(end)]
}
