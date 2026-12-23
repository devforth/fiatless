import AdminForth, { AdminForthDataTypes } from "adminforth";
import type { AdminForthResourceInput, AdminUser, IAdminForth } from "adminforth";
import { randomUUID } from "crypto";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { PASSWORD_MIN_LENGTH, PASSWORD_PATTERN } from "../firstPassword.js";
import { accountsViewOf as accountsView, refuseIfAmplifying, refuseIfLastAdministrator } from "../lockout.js";
import { allowedFor } from "../permissions.js";
import { accountNamed, revokeSessionsOf } from "../sessionStore.js";
import { TWO_FACTOR_RESET, TWO_FACTOR_SECRET } from "../twoFactor.js";
import { logSafe, reasonOf } from "../logSafe.js";
import { stepUpHook } from "../stepUp.js";

function auditSink(adminforth: IAdminForth): ConsoleAuditSink {
  return adminforth.resource("audit_events") as unknown as ConsoleAuditSink;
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
    actions: [
      {
        name: "Reset two-factor",
        icon: "hugeicons:reset-password",
        showIn: { list: false, showButton: true },
        customComponent: "@@/components/TwoFactorReset.vue",
        allowed: allowedFor(TWO_FACTOR_RESET),
        action: async ({ adminforth, adminUser, recordId, extra, response }) => {
          const users = adminforth.resource("admin_users");
          const account = await accountNamed(users, recordId);
          if (!account) return { ok: false, error: "No such account." };
          // The stored spelling: the self-check, the audit row and the session keys compare it as text.
          const id = String(account.id);
          // Otherwise a stolen session plus the password re-enrols the thief's own device.
          if (id === String(adminUser.dbUser?.id)) {
            return { ok: false, error: "You cannot reset your own two-factor sign-in. Ask another security admin." };
          }

          // As on edit: clearing the factor of an account that outranks you is half a takeover.
          const outranking = await refuseIfAmplifying(
            accountsView(adminforth),
            adminUser,
            account.role,
            `Resetting the two-factor sign-in of ${account.email}`,
          );
          if (outranking) return outranking;

          const confirmed = await stepUpHook(
            { adminforth, adminUser, extra: { ...extra, response } },
            `Reset two-factor sign-in of ${account.email}`,
          );
          if (!confirmed.ok) return confirmed;

          const recorded = await guardWithAudit(auditSink(adminforth), {
            adminUser,
            action: "admin_users.twofa_reset",
            targetType: "admin_user",
            targetId: id,
            before: { email: account.email },
            metadata: { was_set_up: Boolean(account[TWO_FACTOR_SECRET]) },
          });
          if (!recorded.ok) return recorded;

          // The cleared factor stops open sessions only until the owner enrols again; revoked, they stay stopped.
          const revoked = async () => {
            try {
              await revokeSessionsOf(users.dataConnector.client, id);
              return true;
            } catch (error: unknown) {
              console.error(`two-factor reset: sessions not revoked: ${reasonOf(error)}`);
              return false;
            }
          };
          // Before the clear too: a cleared factor whose sessions stay open revives them at the next enrolment.
          if (!(await revoked())) {
            return {
              ok: false,
              error: `The two-factor sign-in of ${account.email} was not reset: its open sessions were not ended. Reset it again.`,
            };
          }
          const cleared = await users.update(id, { [TWO_FACTOR_SECRET]: null });
          if (!cleared?.ok) return { ok: false, error: cleared?.error ?? "The two-factor sign-in was not reset." };
          if (!(await revoked())) {
            return {
              ok: false,
              error: `The two-factor sign-in of ${account.email} was reset, but its open sessions were not ended. Reset it again.`,
            };
          }
          return {
            ok: true,
            successMessage: `${account.email} is signed out and sets up a new authenticator at the next sign-in.`,
          };
        },
      },
    ],
  },
  columns: [
    {
      name: "id",
      label: "Account ID",
      primaryKey: true,
      type: AdminForthDataTypes.STRING,
      fillOnCreate: () => randomUUID(),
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
      maxLength: 255, // ck_admin_users_email_length
      // On every write and before the sign-in lookup: no two accounts differ by case, and a sign-in ignores it.
      normalize: (value: unknown) => (typeof value === "string" ? value.trim().toLowerCase() : value),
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
      fillOnCreate: () => new Date().toISOString(),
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

      // New and changed passwords only: a shorter one already stored still signs in. A first password follows it too.
      minLength: PASSWORD_MIN_LENGTH,
      validation: [PASSWORD_PATTERN],
    },
    {
      name: "password_hash",
      type: AdminForthDataTypes.STRING,
      backendOnly: true,
      showIn: { all: false },
    },
    {
      // Set at first start (bootstrapAdmin.ts) and on create below; a sign-in with that password only sets a new one
      // (firstPassword.ts).
      name: "password_change_required",
      type: AdminForthDataTypes.BOOLEAN,
      backendOnly: true,
      showIn: { all: false },
    },
    {
      // A printed first password's end (bootstrapAdmin.ts); a password set here was never printed.
      name: "first_password_expires_at",
      type: AdminForthDataTypes.DATETIME,
      backendOnly: true,
      showIn: { all: false },
    },
    {
      // Also in SERVER_ONLY_FIELDS; backendOnly keeps it out of a show page's live push too.
      name: "twofa_secret",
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
        adminforth,
        extra,
      }: {
        record: any;
        adminUser: AdminUser;
        adminforth: IAdminForth;
        extra?: any;
      }) => {
        // fillOnCreate runs after this hook, so claim the id now or the evidence names "undefined".
        record.id = record.id ?? randomUUID();

        const role = typeof record.role === "string" ? record.role : record.role?.pk;
        // Otherwise admin_users:create alone could mint a security_admin and log in as it.
        const amplifying = await refuseIfAmplifying(
          accountsView(adminforth),
          adminUser,
          record.role,
          `Creating an account in role "${role}"`,
        );
        if (amplifying) return amplifying;

        const confirmed = await stepUpHook({ adminforth, adminUser, extra }, `Create ${role} account ${record.email}`);
        if (!confirmed.ok) return confirmed;

        // Evidence first: an unattributed console account is what an attacker wants.
        const recorded = await guardWithAudit(auditSink(adminforth), {
          adminUser,
          action: "admin_users.create",
          targetType: "admin_user",
          targetId: record.id,
          after: { email: record.email, role: record.role },
        });
        if (!recorded.ok) return recorded;

        record.password_hash = await AdminForth.Utils.generatePasswordHash(record.password);
        // The administrator knows this password: like the first account's, it only sets the account's own.
        record.password_change_required = true;
        return { ok: true };
      },
    },
    edit: {
      beforeSave: async ({
        oldRecord,
        updates,
        adminUser,
        adminforth,
        extra,
      }: {
        oldRecord: any;
        updates: any;
        adminUser: AdminUser;
        adminforth: IAdminForth;
        extra?: any;
      }) => {
        // Never log updates itself: on a password change it holds the plaintext credential.
        console.log(logSafe(`Updating user: ${Object.keys(updates).join(", ")}`));
        if (oldRecord.id === adminUser.dbUser.id && updates.role) {
          return { ok: false, error: "You cannot change your own role." };
        }

        // Both sides: editing an account that outranks you is a takeover too (password is writable here).
        const view = accountsView(adminforth);
        const standing = await refuseIfAmplifying(view, adminUser, oldRecord.role, `Editing ${oldRecord.email}`);
        if (standing) return standing;

        // A foreignResource value can arrive as a string or as { label, pk }, so accept both.
        if (updates.role !== undefined) {
          const nextRole = typeof updates.role === "string" ? updates.role : (updates.role?.pk ?? null);
          const raising = await refuseIfAmplifying(
            view,
            adminUser,
            updates.role,
            `Moving ${oldRecord.email} to "${nextRole}"`,
          );
          if (raising) return raising;

          const refusal = await refuseIfLastAdministrator(
            view,
            { user: { id: oldRecord.id, role: nextRole } },
            `Moving ${oldRecord.email} to "${nextRole}"`,
          );
          if (refusal) return refusal;
        }

        const confirmed = await stepUpHook({ adminforth, adminUser, extra }, `Change account ${oldRecord.email}`);
        if (!confirmed.ok) return confirmed;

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
          updates.password_hash = await AdminForth.Utils.generatePasswordHash(updates.password);
          // The printed first password is gone, so is its deadline.
          updates.first_password_expires_at = null;
        }
        return { ok: true };
      },
      // After the hash is stored, so no session the old password opens survives; the editor's own stays open.
      afterSave: async ({
        oldRecord,
        updates,
        adminUser,
        adminforth,
      }: {
        oldRecord: any;
        updates: any;
        adminUser: AdminUser;
        adminforth: IAdminForth;
      }) => {
        if (!updates.password) return { ok: true };
        const id = String(oldRecord.id);
        const own = id === String(adminUser.dbUser?.id) ? (adminUser as { sessionId?: string }).sessionId : undefined;
        try {
          await revokeSessionsOf(adminforth.resource("admin_users").dataConnector.client, id, own);
        } catch (error: unknown) {
          console.error(`password change: sessions not revoked: ${reasonOf(error)}`);
          return {
            ok: false,
            error: `The password of ${oldRecord.email} was changed, but its open sessions were not ended. Save the new password again.`,
          };
        }
        return { ok: true };
      },
    },
    delete: {
      beforeSave: async ({
        record,
        adminUser,
        adminforth,
        extra,
      }: {
        record: any;
        adminUser: AdminUser;
        adminforth: IAdminForth;
        extra?: any;
      }) => {
        // Deleting an account that outranks you removes a check on you.
        const outranking = await refuseIfAmplifying(
          accountsView(adminforth),
          adminUser,
          record.role,
          `Deleting ${record.email}`,
        );
        if (outranking) return outranking;

        const refusal = await refuseIfLastAdministrator(
          accountsView(adminforth),
          { user: { id: record.id, role: null } },
          `Deleting ${record.email}`,
        );
        if (refusal) return refusal;

        const confirmed = await stepUpHook({ adminforth, adminUser, extra }, `Delete account ${record.email}`);
        if (!confirmed.ok) return confirmed;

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
