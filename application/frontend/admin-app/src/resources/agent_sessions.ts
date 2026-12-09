import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput } from "adminforth";

// The assistant plugin writes through the data API; the console only reads, and only security_admin by default.
export default {
  dataSource: "maindb",
  table: "agent_sessions",
  resourceId: "agent_sessions",
  label: "Assistant conversations",
  recordLabel: (r) => String(r.title ?? r.id),
  options: {
    allowedActions: { create: false, edit: false, delete: false, filter: false },
    defaultSort: { columnName: "last_active_at", direction: "desc" },
  },
  columns: [
    { name: "id", label: "Conversation ID", primaryKey: true, type: AdminForthDataTypes.STRING },
    { name: "title", label: "Title", type: AdminForthDataTypes.STRING },
    {
      name: "asker_id",
      label: "Asked by",
      type: AdminForthDataTypes.STRING,
      foreignResource: { resourceId: "admin_users" },
    },
    { name: "last_active_at", label: "Last active", type: AdminForthDataTypes.DATETIME },
  ],
} as AdminForthResourceInput;
