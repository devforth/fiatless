import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// Operator read model. AdminForth connects as fiatless_admin, which holds
// SELECT and nothing else on this table, so the read-only options below are a
// UI courtesy — the database is what enforces it.
export default {
  dataSource: "maindb",
  table: "outbound_canonical_reorg_cases",
  resourceId: "outbound_canonical_reorg_cases",
  label: "Reorg Cases",
  recordLabel: (r) => `${r.id}`,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
  },
  columns: [
    {
      name: "id",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "project_id",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "blockchain_id",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "withdrawal_id",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "status",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "reason_code",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "tx_hash",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "former_withdrawal_status",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "former_transaction_state",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "former_inclusion_position",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "former_inclusion_block_hash",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "detected_at",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "reappeared_at",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "operator_attention_at",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "resolved_at",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "audit_event_id",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "created_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "updated_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
