package confirmationworker

import (
	"fmt"
	"strings"
	"testing"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"

	"github.com/google/uuid"
)

// n more Tron customer addresses; their TVM topics.
func seedTronCustomers(t *testing.T, f tronArrivals, n int) []string {
	t.Helper()
	topics := seedTronCustomersUnanalyzed(t, f, n)
	// Production's autovacuum keeps statistics on the customers; what is written next is fresh.
	mustExec(t, f.db, `ANALYZE`)
	return topics
}

// The same before any ANALYZE has seen them, as right after a bulk provisioning.
func seedTronCustomersUnanalyzed(t *testing.T, f tronArrivals, n int) []string {
	t.Helper()
	addresses, topics := make([]string, n), make([]string, n)
	for index := range addresses {
		raw := make([]byte, 20)
		raw[0] = 0xc7
		copy(raw[16:], []byte{byte(index >> 24), byte(index >> 16), byte(index >> 8), byte(index)})
		parsed, err := tronaddress.NewTronAddressFromBytes(append([]byte{0x41}, raw...))
		if err != nil {
			t.Fatal(err)
		}
		addresses[index], topics[index] = parsed.String(), "0x"+strings.Repeat("0", 24)+fmt.Sprintf("%x", raw)
	}
	var meta uuid.UUID
	if err := f.db.Raw(`SELECT id FROM wallet_meta WHERE blockchain_id = ?`, f.blockchainID).Row().Scan(&meta); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `
		WITH made AS (
		    INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		    SELECT gen_random_uuid(), address, ?, 1000 + ordinality::int, 'm/44''/195''/0''/0/' || (1000 + ordinality),
		           now(), now()
		      FROM unnest(?::text[]) WITH ORDINALITY AS address
		    RETURNING id, address)
		INSERT INTO deposit_wallets (id, blockchain_id, wallet_id, external_id,
		    actual_address_type, address, status, requested_by)
		SELECT made.id, ?, made.id, 'many-' || made.address, 'tron_base58check', made.address,
		       'active', 'many-test'
		  FROM made`, meta, "{"+strings.Join(addresses, ",")+"}", f.blockchainID)
	return topics
}
