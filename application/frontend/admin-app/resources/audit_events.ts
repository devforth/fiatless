import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { sensitiveColumn } from "../permissions.js";

// Operator read model. AdminForth connects as fiatless_admin, which holds
// SELECT and INSERT on this table — the console writes its own evidence here.
// Nothing can edit or delete a row: the audit_events_append_only trigger
// rejects UPDATE and DELETE outright, so the read-only options below are a UI
// courtesy — the database is what enforces it.
export default {
  dataSource: "maindb",
  table: "audit_events",
  resourceId: "audit_events",
  label: "Audit Events",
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
      name: "occurred_at",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "actor_type",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "actor_id",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "action",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "target_type",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "target_id",
      type: AdminForthDataTypes.STRING,
    },
    // The three payload columns carry, verbatim, whatever the hook that wrote
    // the row put in them -- a withdrawal's destination address, a role's whole
    // grant list -- so each is gated like the columns it re-serves. Without
    // this, withholding a column from a role and then letting that role open
    // this screen withholds nothing. See SENSITIVE_FIELDS in permissions.ts.
    {
      name: "before_state",
      type: AdminForthDataTypes.JSON,
      ...sensitiveColumn("audit_events", "before_state", { list: false, filter: false }),
    },
    {
      name: "after_state",
      type: AdminForthDataTypes.JSON,
      ...sensitiveColumn("audit_events", "after_state", { list: false, filter: false }),
    },
    {
      name: "metadata",
      type: AdminForthDataTypes.JSON,
      ...sensitiveColumn("audit_events", "metadata", { list: false, filter: false }),
    },
    {
      name: "project_id",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "api_key_id",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "request_id",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "source_ip",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "user_agent",
      type: AdminForthDataTypes.TEXT,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "created_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
