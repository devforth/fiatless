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
  label: "Admin Users",
  recordLabel: (r) => `${r.email}`,
  // No allowedActions here: withPermissionGates in index.ts binds all six to
  // `admin_users:<action>`, the same as every other resource. Declaring them
  // twice is how this console ended up with a Vue component comparing role
  // strings beside a matrix that had already decided.
  options: {
    // A short list of people, alphabetical by the name it is keyed on.
    defaultSort: { columnName: "email", direction: "asc" },
    showFieldGroups: [
      { groupName: "Account", columns: ["email", "role"] },
      { groupName: "Record details", columns: ["created_at", "id"] },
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
      label: "Email address",
      required: true,
      isUnique: true,
      type: AdminForthDataTypes.STRING,
      validation: [
        {
          regExp: "^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\\.[a-zA-Z]{2,}$",
          message: "Email is not valid, must be in format example@test.com",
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
      // A reference to an admin_roles row as of migration 19, where it used to
      // be one of three literals in a CHECK. The dropdown is therefore whatever
      // roles exist -- including one created five minutes ago -- and the
      // foreign key is what refuses a name that has no row.
      name: "role",
      label: "Assigned role",
      type: AdminForthDataTypes.STRING,
      required: { create: true },
      foreignResource: {
        resourceId: "admin_roles",
      },
    },
    {
      name: "password",
      virtual: true, // field will not be persisted into db
      required: { create: true }, // make required only on create page
      editingNote: { edit: "Leave empty to keep password unchanged" },
      type: AdminForthDataTypes.STRING,
      showIn: {
        show: false,
        list: false,
        filter: false,
      },
      masked: true, // to show stars in input field

      minLength: 8,
      validation: [
        AdminForth.Utils.PASSWORD_VALIDATORS.UP_LOW_NUM,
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
        // fillOnCreate runs AFTER this hook, so record.id would be undefined
        // and the evidence would name target "undefined". Claim the id now;
        // fillOnCreate only fills a value that is still undefined.
        record.id = record.id ?? randomUUID();

        // An account cannot create one stronger than itself -- otherwise
        // `admin_users:create` alone mints a security_admin and logs in as it.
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
        // Never log the updates object itself: on a password change it carries the
        // PLAINTEXT credential before hashing, and stdout feeds log aggregation.
        console.log("Updating user", { fields: Object.keys(updates) });
        if (oldRecord.id === adminUser.dbUser.id && updates.role) {
          return { ok: false, error: "You cannot change your own role" };
        }

        // BOTH SIDES of the edit, against the actor's own grants. Editing an
        // account that already outranks you is a takeover -- `password` is
        // writable here, it is only hidden from show, list and filter -- and
        // raising one into a stronger role is the same attack forwards. See
        // lockout.ts.
        const view = accountsView(adminforth);
        const standing = await refuseIfAmplifying(
          view, adminUser, oldRecord.role, `Editing ${oldRecord.email}`,
        );
        if (standing) return standing;

        // Moving somebody else off the role that administers roles can be the
        // last such move. A foreignResource column is rewritten to
        // { label, pk } when it is READ, so a written value can arrive either
        // way and both spellings are accepted here.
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

        // The audit row carries field NAMES; redactSecrets in consoleAudit.ts
        // keeps the plaintext password out of the values.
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

        // The deleted account holds nothing afterwards, so it cannot be the one
        // that repairs a console nobody else can administer.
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
