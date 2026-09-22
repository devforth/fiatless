import AdminForth, { AdminForthDataTypes } from "adminforth";
import type {
  AdminForthResourceInput,
  AdminForthResource,
  AdminUser,
  IAdminForth,
} from "adminforth";
import { randomUUID } from "crypto";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { refuseIfAmplifying, refuseIfLastAdministrator, type AccountsView } from "../lockout.js";

function auditSink(adminforth: IAdminForth): ConsoleAuditSink {
  return adminforth.resource("audit_events") as unknown as ConsoleAuditSink;
}

function accountsView(adminforth: IAdminForth): AccountsView {
  return {
    users: () =>
      adminforth.resource("admin_users").list([], 1000, 0, [], ["id", "role"]) as Promise<
        { id: string; role?: unknown }[]
      >,
    roles: () =>
      adminforth.resource("admin_roles").list([], 1000, 0, [], ["name", "permissions"]) as Promise<
        { name: string; permissions?: unknown }[]
      >,
  };
}

export default {
  dataSource: "maindb",
  table: "admin_users",
  resourceId: "admin_users",
  label: "Users",
  recordLabel: (r) => `${r.email}`,
  options: {
    defaultSort: { columnName: "email", direction: "asc" },
    showFieldGroups: [
      { groupName: "Account", columns: ["email", "role"] },
      { groupName: "Identifiers", columns: ["created_at", "id"] },
    ],
  },
  columns: [
    {
      name: "id",
      label: "Account ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      fillOnCreate: ({ initialRecord, adminUser }) => randomUUID(),
      showIn: {
        edit: false,
        create: false,
      },
    },
    {
      name: "email",
      label: "Email",
      required: true,
      isUnique: true,
      type: AdminForthDataTypes.STRING,
      validation: [
        {
          regExp: "^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\\.[a-zA-Z]{2,}$",
          message: "Enter a valid email address.",
        },
      ],
    },
    {
      name: "created_at",
      label: "Created",
      type: AdminForthDataTypes.DATETIME,
      showIn: {
        edit: false,
        create: false,
      },
      fillOnCreate: ({ initialRecord, adminUser }) => new Date().toISOString(),
    },
    {
      name: "role",
      label: "Role",
      type: AdminForthDataTypes.STRING,
      required: { create: true },
      foreignResource: {
        resourceId: "admin_roles",
      },
    },
    {
      name: "password",
      virtual: true,
      required: { create: true },
      editingNote: { edit: "Leave empty to keep the current password." },
      type: AdminForthDataTypes.STRING,
      showIn: {
        show: false,
        list: false,
        filter: false,
      },
      masked: true,

      minLength: 8,
      validation: [
        { ...AdminForth.Utils.PASSWORD_VALIDATORS.UP_LOW_NUM, message: "Use an uppercase letter, a lowercase letter and a digit." },
      ],
    },
    {
      name: "password_hash",
      type: AdminForthDataTypes.STRING,
      backendOnly: true,
      showIn: { all: false },
    },
  ],
  hooks: {
    create: {
      beforeSave: async ({
        record,
        adminUser,
        resource,
        adminforth,
      }: {
        record: any;
        adminUser: AdminUser;
        resource: AdminForthResource;
        adminforth: IAdminForth;
      }) => {
        // fillOnCreate runs after this hook, so claim the id now or the evidence names "undefined".
        record.id = record.id ?? randomUUID();

        // Otherwise admin_users:create alone could mint a security_admin and log in as it.
        const amplifying = await refuseIfAmplifying(
          accountsView(adminforth),
          adminUser,
          typeof record.role === "string" ? record.role : (record.role?.pk ?? null),
          `Creating an account in role "${typeof record.role === "string" ? record.role : record.role?.pk}"`,
        );
        if (amplifying) return amplifying;

        // Evidence first: an unattributed console account is what an attacker wants.
        const recorded = await guardWithAudit(auditSink(adminforth), {
          adminUser,
          action: "admin_users.create",
          targetType: "admin_user",
          targetId: record.id,
          after: { email: record.email, role: record.role },
        });
        if (!recorded.ok) return recorded;

        record.password_hash = await AdminForth.Utils.generatePasswordHash(
          record.password
        );
        return { ok: true };
      },
    },
    edit: {
      beforeSave: async ({
        oldRecord,
        updates,
        adminUser,
        resource,
        adminforth,
      }: {
        oldRecord: any;
        updates: any;
        adminUser: AdminUser;
        resource: AdminForthResource;
        adminforth: IAdminForth;
      }) => {
        // Never log updates itself: on a password change it holds the plaintext credential.
        console.log("Updating user", { fields: Object.keys(updates) });
        if (oldRecord.id === adminUser.dbUser.id && updates.role) {
          return { ok: false, error: "You cannot change your own role." };
        }

        // Both sides: editing an account that outranks you is a takeover too (password is writable here).
        const view = accountsView(adminforth);
        const standing = await refuseIfAmplifying(
          view, adminUser, oldRecord.role, `Editing ${oldRecord.email}`,
        );
        if (standing) return standing;

        // A foreignResource value can arrive as a string or as { label, pk }, so accept both.
        if (updates.role !== undefined) {
          const nextRole =
            typeof updates.role === "string" ? updates.role : (updates.role?.pk ?? null);
          const raising = await refuseIfAmplifying(
            view, adminUser, nextRole, `Moving ${oldRecord.email} to "${nextRole}"`,
          );
          if (raising) return raising;

          const refusal = await refuseIfLastAdministrator(
            view,
            { user: { id: oldRecord.id, role: nextRole } },
            `Moving ${oldRecord.email} to "${nextRole}"`,
          );
          if (refusal) return refusal;
        }

        // redactSecrets keeps the plaintext password out of the audit values.
        const recorded = await guardWithAudit(auditSink(adminforth), {
          adminUser,
          action: "admin_users.edit",
          targetType: "admin_user",
          targetId: oldRecord.id,
          before: { email: oldRecord.email, role: oldRecord.role },
          after: updates,
          metadata: { changed_fields: Object.keys(updates) },
        });
        if (!recorded.ok) return recorded;

        if (updates.password) {
          updates.password_hash = await AdminForth.Utils.generatePasswordHash(
            updates.password
          );
        }
        return { ok: true };
      },
    },
    delete: {
      beforeSave: async ({
        record,
        adminUser,
        adminforth,
      }: {
        record: any;
        adminUser: AdminUser;
        adminforth: IAdminForth;
      }) => {
        // Deleting an account that outranks you removes a check on you.
        const outranking = await refuseIfAmplifying(
          accountsView(adminforth), adminUser, record.role, `Deleting ${record.email}`,
        );
        if (outranking) return outranking;

        const refusal = await refuseIfLastAdministrator(
          accountsView(adminforth),
          { user: { id: record.id, role: null } },
          `Deleting ${record.email}`,
        );
        if (refusal) return refusal;

        return guardWithAudit(auditSink(adminforth), {
          adminUser,
          action: "admin_users.delete",
          targetType: "admin_user",
          targetId: record.id,
          before: { email: record.email, role: record.role },
        });
      },
    },
  },
} as AdminForthResourceInput;
