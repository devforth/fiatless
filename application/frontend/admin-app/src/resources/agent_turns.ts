import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// Transcripts, kept 30 days. Read-only here; the audit trail, not this table, is the record of use.
export default {
  dataSource: "maindb",
  table: "agent_turns",
  resourceId: "agent_turns",
  label: "Assistant transcripts",
  options: {
    allowedActions: { create: false, edit: false, delete: false, filter: false },
    defaultSort: { columnName: "created_at", direction: "desc" },
  },
  columns: [
    { name: "id", label: "Turn ID", primaryKey: true, type: AdminForthDataTypes.STRING },
    {
      name: "session_id",
      label: "Conversation",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "agent_sessions" },
    },
    { name: "created_at", label: "Asked", type: AdminForthDataTypes.DATETIME },
    { name: "prompt", label: "Question", type: AdminForthDataTypes.TEXT },
    { name: "response", label: "Answer", type: AdminForthDataTypes.TEXT },
  ],
} as AdminForthResourceInput;
