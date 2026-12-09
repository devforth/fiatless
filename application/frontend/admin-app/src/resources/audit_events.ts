import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";
import { actorColumn, sensitiveColumn } from "../permissions.js";
import { auditSentence } from "../../custom/shared/auditEvents.js";

// Append-only: the audit_events_append_only trigger rejects UPDATE and DELETE; the action flags below are only UI.
export default {
  dataSource: "maindb",
  table: "audit_events",
  resourceId: "audit_events",
  label: "Audit log",
  recordLabel: auditSentence,
  options: {
    allowedActions: { edit: false, delete: false, create: false },
    showFieldGroups: [
      { groupName: "Event", columns: ["occurred_at", "actor_type", "actor_id", "action"] },
      { groupName: "Target", columns: ["target_type", "target_id"] },
      { groupName: "Evidence", columns: ["before_state", "after_state", "metadata"] },
      { groupName: "Source", columns: ["source_ip", "user_agent", "request_id"] },
      { groupName: "Identifiers", columns: ["id", "created_at"] },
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
        { value: "system", label: "System" },
        { value: "worker", label: "Worker" },
      ],
    },
    {
      name: "actor_id",
      label: "Actor",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "action",
      label: "Action",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "target_type",
      label: "Target type",
      type: AdminForthDataTypes.STRING,
    },
    {
      name: "target_id",
      label: "Target ID",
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
      label: "Metadata",
      type: AdminForthDataTypes.JSON,
      ...sensitiveColumn("audit_events", "metadata", { list: false, filter: false }),
    },
    // Where a change came from (the console's own request, or an API key's), on the show page only.
    { name: "source_ip", label: "Source IP", type: AdminForthDataTypes.STRING, ...actorColumn() },
    { name: "user_agent", label: "User agent", type: AdminForthDataTypes.STRING, ...actorColumn() },
    { name: "request_id", label: "Request ID", type: AdminForthDataTypes.STRING, ...actorColumn() },
    {
      name: "created_at",
      label: "Recorded",
      type: AdminForthDataTypes.DATETIME,
      showIn: { show: true, list: false, filter: false },
    },
  ],
} as AdminForthResourceInput;
