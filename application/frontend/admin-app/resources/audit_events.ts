import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { sensitiveColumn } from "../permissions.js";
import { auditSentence } from "../custom/auditEvents.js";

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
  recordLabel: auditSentence,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    showFieldGroups: [
      { groupName: "Event", columns: ["occurred_at", "actor_type", "actor_id", "action"] },
      { groupName: "Record affected", columns: ["target_type", "target_id"] },
      { groupName: "Recorded evidence", columns: ["before_state", "after_state", "metadata"] },
      { groupName: "Request context", columns: ["api_key_id", "request_id", "source_ip", "user_agent"] },
      { groupName: "Record details", columns: ["id", "created_at"] },
    ],
    // A log that only grows, read backwards from now. It rendered
    // oldest-first, so the operator landed on the first page ever written.
    defaultSort: { columnName: "occurred_at", direction: "desc" },
  },
  columns: [
    {
      name: "id",
      label: "Event ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "occurred_at",
      label: "Occurred",
      type: AdminForthDataTypes.DATETIME,
    },
    {
      name: "actor_type",
      label: "Actor type",
      type: AdminForthDataTypes.STRING,
      enum: [
        { value: "admin_user", label: "Admin user" },
        { value: "api_key", label: "API key" },
        { value: "system", label: "System" },
        { value: "worker", label: "Worker" },
      ],
    },
    {
      name: "actor_id",
      label: "Recorded actor",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "action",
      label: "Recorded action",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "target_type",
      label: "Record type",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "target_id",
      label: "Record ID",
      type: AdminForthDataTypes.STRING,
    },
    // The three payload columns carry, verbatim, whatever the hook that wrote
    // the row put in them -- a withdrawal's destination address, a role's whole
    // grant list -- so each is gated like the columns it re-serves. Without
    // this, withholding a column from a role and then letting that role open
    // this screen withholds nothing. See SENSITIVE_FIELDS in permissions.ts.
    {
      name: "before_state",
      label: "Before state",
      type: AdminForthDataTypes.JSON,
      ...sensitiveColumn("audit_events", "before_state", { list: false, filter: false }),
    },
    {
      name: "after_state",
      label: "After state",
      type: AdminForthDataTypes.JSON,
      ...sensitiveColumn("audit_events", "after_state", { list: false, filter: false }),
    },
    {
      name: "metadata",
      label: "Additional evidence",
      type: AdminForthDataTypes.JSON,
      ...sensitiveColumn("audit_events", "metadata", { list: false, filter: false }),
    },
    {
      name: "api_key_id",
      label: "API key ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "request_id",
      label: "Request ID",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "source_ip",
      label: "Source IP address",
      type: AdminForthDataTypes.STRING,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "user_agent",
      label: "Client user agent",
      type: AdminForthDataTypes.TEXT,
      showIn: { show: true, list: false, filter: false },
    },
    {
      name: "created_at",
      label: "Recorded in audit log",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
