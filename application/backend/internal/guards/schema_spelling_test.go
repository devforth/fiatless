package guards

import (
	"regexp"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Strings are text and times are timestamptz: a length that matters is a named CHECK, and a time is an instant.
func TestEveryStringIsTextAndEveryTimeIsTimestamptz(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	var columns []string
	if err := db.Raw(`
		SELECT c.relname || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod)
		  FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
		 WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'v') AND a.attnum > 0 AND NOT a.attisdropped
		   AND (a.atttypid IN ('varchar'::regtype, 'bpchar'::regtype, 'timestamp'::regtype)
		        OR (a.atttypid = 'timestamptz'::regtype AND a.atttypmod <> -1))
		 ORDER BY 1
	`).Scan(&columns).Error; err != nil {
		t.Fatalf("read the column types: %v", err)
	}
	var functions []string
	if err := db.Raw(`
		SELECT proname FROM pg_proc
		 WHERE pronamespace = 'public'::regnamespace AND prosrc ~* '\mvarchar\M|character varying|without time zone'
		 ORDER BY 1
	`).Scan(&functions).Error; err != nil {
		t.Fatalf("read the function bodies: %v", err)
	}
	if len(columns) > 0 || len(functions) > 0 {
		t.Fatalf("columns %v and function bodies %v spell a varchar, a char, a naive or a sized timestamp: use text, "+
			"with a ck_<table>_<column>_length CHECK where the length matters, and timestamptz", columns, functions)
	}
}

// A CHECK or foreign key PostgreSQL named (<table>_<column>_check, <table>_checkN, <table>_<column>_fkey) tells
// whoever reads the refusal nothing; ck_<table>_<rule> and fk_<table>_<target> do.
func TestEveryCheckAndForeignKeyIsNamedForItsRule(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	var unnamed []string
	if err := db.Raw(`
		SELECT conrelid::regclass || ' ' || conname FROM pg_constraint
		 WHERE connamespace = 'public'::regnamespace AND contype IN ('c', 'f')
		   AND conname ~ '_(check[0-9]*|fkey)$' AND conname !~ '^(ck|fk)_'
		 ORDER BY 1
	`).Scan(&unnamed).Error; err != nil {
		t.Fatalf("read the constraint names: %v", err)
	}
	if len(unnamed) > 0 {
		t.Fatalf("constraints named by PostgreSQL, not for their rule: %v", unnamed)
	}
}

// The strings a merchant or an operator types keep a bound, counted in characters as the API's maxLength counts them.
var typedLengths = []struct {
	table, column string
	limit         int
}{
	{"admin_roles", "label", 255},
	{"admin_users", "email", 255},
	{"agent_sessions", "title", 255},
	{"audit_events", "target_id", 255},
	{"blockchains", "name", 255},
	{"blockchains", "network", 50},
	{"blockchains", "symbol", 50},
	{"chains", "code", 100},
	{"chains", "name", 255},
	{"chains", "symbol", 50},
	{"coins", "code", 100},
	{"coins", "name", 255},
	{"coins", "symbol", 50},
	{"deposit_wallets", "external_id", 255},
	{"idempotency_keys", "idempotency_key", 255},
	{"mcp_connections", "name", 255},
	{"webhook_endpoints", "description", 255},
	{"withdrawals", "external_id", 255},
}

func TestTheStringsPeopleTypeKeepTheirLength(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	for _, typed := range typedLengths {
		name := "ck_" + typed.table + "_" + typed.column + "_length"
		var definition string
		if err := db.Raw(`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = ? AND conrelid = ?::regclass`,
			name, "public."+typed.table).Scan(&definition).Error; err != nil || definition == "" {
			t.Errorf("%s: %q, %v; want the CHECK that bounds %s.%s", name, definition, err, typed.table, typed.column)
			continue
		}
		column := regexp.MustCompile(`\b` + typed.column + `\b`)
		for _, length := range []int{typed.limit, typed.limit + 1} {
			// Two-byte letters: the bound counts characters, not bytes.
			value := "'" + strings.Repeat("é", length) + "'::text"
			var admitted bool
			if err := db.Raw("SELECT " + column.ReplaceAllString(strings.TrimPrefix(definition, "CHECK "), value)).
				Scan(&admitted).Error; err != nil {
				t.Fatalf("evaluate %s at %d characters: %v", name, length, err)
			}
			if admitted != (length <= typed.limit) {
				t.Errorf("%s admits %d characters: %v, want %v", name, length, admitted, length <= typed.limit)
			}
		}
	}
}
