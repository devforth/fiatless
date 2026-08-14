// Package release holds the repository-owned release contracts that need a
// real PostgreSQL instance to be checkable.
//
// The text-only half of the release contract — image hardening, credential
// containment, transport admission, the migration manifest and the shape of
// the production composition — lives in
// scripts/release/verify-production-contract.sh, which needs no database and no
// network. This package exists for the one part that cannot be checked by
// reading files: whether the restore evidence query in
// application/deploy/restore/restore-contract.sql actually distinguishes a
// faithful restore from a lossy one.
//
// It contains no production code on purpose. Nothing here asserts that a
// backup service exists or that a restore drill was performed; both remain
// human-owned mainnet release gates.
package release
