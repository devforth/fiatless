import type AdminForth from "adminforth";

// Intentionally registers nothing. Legacy chain-specific sweep endpoints can
// broadcast directly and remain unavailable until a durable, fenced,
// reconciled sweep workflow replaces them.
export function initSweepingApi(_admin: AdminForth): void {}
