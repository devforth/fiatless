import { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput, AdminUser, IAdminForth } from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { stepUpHook } from "../stepUp.js";
import { readableText } from "../../custom/shared/treasuryCount.js";

const auditSink = (adminforth: IAdminForth) => adminforth.resource("audit_events") as unknown as ConsoleAuditSink;

type Hook = {
  record?: any;
  oldRecord?: any;
  updates?: any;
  adminUser: AdminUser;
  adminforth: IAdminForth;
  extra?: any;
};

// No secret or hash: the trail is readable by every console user.
const described = (record: any) => ({
  name: record.name,
  read_only: record.read_only,
  oauth_client_id: record.oauth_client_id ?? null,
});

// @adminforth/mcp's auth secrets: it writes them as each account (asSystem), so every write is audited here. No console
// action reaches the table itself; an account manages its own connections on its AI clients page.
export default {
  dataSource: "maindb",
  table: "mcp_connections",
  resourceId: "mcp_connections",
  label: "AI client connections",
  recordLabel: (r) => String(r.name ?? r.id),
  options: {
    allowedActions: { list: false, show: false, filter: false, create: false, edit: false, delete: false },
  },
  columns: [
    { name: "id", primaryKey: true, type: AdminForthDataTypes.STRING },
    { name: "name", type: AdminForthDataTypes.STRING },
    { name: "secret_hash", type: AdminForthDataTypes.STRING },
    { name: "user_id", type: AdminForthDataTypes.STRING },
    { name: "created_at", type: AdminForthDataTypes.DATETIME },
    { name: "last_used_at", type: AdminForthDataTypes.DATETIME },
    { name: "last_used_by_agent", type: AdminForthDataTypes.STRING },
    { name: "read_only", type: AdminForthDataTypes.BOOLEAN },
    { name: "oauth_client_id", type: AdminForthDataTypes.STRING },
  ],
  hooks: {
    create: {
      beforeSave: async ({ record, adminUser, adminforth, extra }: Hook) => {
        // Every connection starts read-only, a secret or a sign-in alike: full access is given on the AI clients page.
        record.read_only = true;
        // The audit log and a full-access change name the connection by it (the backend's PlainValue rule).
        record.name = String(record.name ?? "").trim();
        if ([...record.name].length > 255 || !readableText(record.name)) {
          return { ok: false, error: "A connection's name is 1 to 255 printable characters." };
        }
        // An OAuth sign-in's connection comes on the client's own call: its consent asked (stepUpConsent).
        if (!record.oauth_client_id) {
          const confirmed = await stepUpHook({ adminforth, adminUser, extra }, `Connect AI client ${record.name}`);
          if (!confirmed.ok) return confirmed;
        }
        return guardWithAudit(auditSink(adminforth), {
          adminUser,
          action: "mcp_connections.create",
          targetType: "mcp_connection",
          targetId: record.id,
          after: described(record),
        });
      },
    },
    edit: {
      beforeSave: async ({ oldRecord, updates, adminUser, adminforth, extra }: Hook) => {
        // Full access asks for a code; taking it away does not, as revoking a connection does not.
        if (updates.read_only !== true) {
          const confirmed = await stepUpHook(
            { adminforth, adminUser, extra },
            `Give AI client ${oldRecord.name} full access`,
          );
          if (!confirmed.ok) return confirmed;
        }
        return guardWithAudit(auditSink(adminforth), {
          adminUser,
          action: "mcp_connections.access",
          targetType: "mcp_connection",
          targetId: oldRecord.id,
          before: { name: oldRecord.name, read_only: oldRecord.read_only },
          after: { read_only: updates.read_only },
        });
      },
    },
    delete: {
      beforeSave: async ({ record, adminUser, adminforth }: Hook) =>
        guardWithAudit(auditSink(adminforth), {
          adminUser,
          action: "mcp_connections.revoke",
          targetType: "mcp_connection",
          targetId: record.id,
          before: described(record),
        }),
    },
  },
} as AdminForthResourceInput;
