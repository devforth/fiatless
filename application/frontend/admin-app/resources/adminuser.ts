import AdminForth, { AdminForthDataTypes } from "adminforth";
import type {
  AdminForthResourceInput,
  AdminForthResource,
  AdminUser,
  IAdminForth,
} from "adminforth";
import { randomUUID } from "crypto";
import { ADMIN_ROLES, allowedFor } from "../roles.js";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";

/**
 * Who holds an account here is itself privileged information, so the identity
 * table is not part of the read model every console user gets: only
 * security_admin lists, shows, creates, edits or deletes it. roles.ts holds the
 * whole matrix and why it separates identity administration from network
 * operations.
 */
const identityAdministration = allowedFor("admin_users.read");

function auditSink(adminforth: IAdminForth): ConsoleAuditSink {
  return adminforth.resource("audit_events") as unknown as ConsoleAuditSink;
}

const ROLE_LABELS: Record<(typeof ADMIN_ROLES)[number], string> = {
  observer: "Observer — read only",
  operator: "Operator — read and network configuration",
  security_admin: "Security Admin — read and user administration",
};

export default {
  dataSource: "maindb",
  table: "admin_users",
  resourceId: "admin_users",
  label: "Admin Users",
  recordLabel: (r) => `👤 ${r.email}`,
  options: {
    allowedActions: {
      list: identityAdministration,
      show: identityAdministration,
      filter: identityAdministration,
      create: allowedFor("admin_users.create"),
      edit: allowedFor("admin_users.edit"),
      delete: allowedFor("admin_users.delete"),
    },
  },
  columns: [
    {
      name: "id",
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
      required: true,
      isUnique: true,
      type: AdminForthDataTypes.STRING,
      validation: [
        // you can also use AdminForth.Utils.EMAIL_VALIDATOR which is alias to this object
        {
          regExp: "^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\\.[a-zA-Z]{2,}$",
          message: "Email is not valid, must be in format example@test.com",
        },
      ],
    },
    {
      name: "created_at",
      type: AdminForthDataTypes.DATETIME,
      showIn: {
        edit: false,
        create: false,
      },
      fillOnCreate: ({ initialRecord, adminUser }) => new Date().toISOString(),
    },
    {
      // The three roles. The database holds the same closed set in the
      // `ck_admin_users_role` CHECK constraint, so a role this list does not
      // offer cannot be stored by anything that bypasses the form either.
      name: "role",
      type: AdminForthDataTypes.STRING,
      enum: ADMIN_ROLES.map((value) => ({ value, label: ROLE_LABELS[value] })),
    },
    {
      name: "password",
      virtual: true, // field will not be persisted into db
      required: { create: true }, // make required only on create page
      editingNote: { edit: "Leave empty to keep password unchanged" },
      type: AdminForthDataTypes.STRING,
      showIn: {
        // to show field only on create and edit pages
        show: false,
        list: false,
        filter: false,
      },
      masked: true, // to show stars in input field

      minLength: 8,
      validation: [
        // request to have at least 1 digit, 1 upper case, 1 lower case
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
        // The id column is filled by fillOnCreate, which the connector runs
        // AFTER this hook — so record.id is undefined here and the evidence
        // would name target "undefined". Claim the id now; fillOnCreate only
        // fills a value that is still undefined, so the row keeps this one and
        // the audit trail joins to the account it created.
        record.id = record.id ?? randomUUID();

        // Evidence first: a console account nobody can be named for is exactly
        // the account an attacker would want to create.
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
