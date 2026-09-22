import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { sensitiveColumn } from "../permissions.js";
import { auditSentence } from "../custom/auditEvents.js";

// Append-only: the audit_events_append_only trigger rejects UPDATE and DELETE; the action flags below are only UI.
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
      { groupName: "Request context", columns: ["request_id", "source_ip", "user_agent"] },
      { groupName: "Record details", columns: ["id", "created_at"] },
    ],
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
    // Payloads repeat withheld values verbatim, so each is gated like the columns it re-serves.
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
