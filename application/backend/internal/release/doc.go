// Package release holds the release contracts that need a real PostgreSQL to
// check: whether the restore evidence query in
// application/deploy/restore/restore-contract.sql distinguishes a faithful
// restore from a lossy one. The text-only half lives in
// scripts/release/verify-production-contract.sh. No production code.
package release
