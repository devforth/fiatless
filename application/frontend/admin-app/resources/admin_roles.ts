import { AdminForthDataTypes, AdminForthFilterOperators } from "adminforth";
import type {
  AdminForthResourceInput,
  AdminUser,
  AfterDataSourceResponseFunction,
  IAdminForth,
} from "adminforth";
import {
  WILDCARD,
  catalogInputFromConfig,
  catalogKeys,
  grantsOf,
  permissionsOf,
  roleSummary,
  type CatalogSection,
} from "../permissions.js";
import { amplification, refuseIfLastAdministrator, type AccountsView } from "../lockout.js";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { seedRoleGrants } from "../seedRoles.js";

// Migration 19's placeholder rows carry this label and the boot fill (seedRoles.ts) takes only those rows.
// The database refuses it from the console (admin_roles_placeholder_label_guard).
export const SEED_PLACEHOLDER_LABEL =
  "Seeded at version 19 from an existing account; the console fills the permissions on boot";
// What a placeholder becomes once an administrator saves it.
export const RETIRED_PLACEHOLDER_LABEL = "Seeded at version 19 from an existing account";

let permissionCatalog: CatalogSection[] = [];

export function setPermissionCatalog(catalog: CatalogSection[]): void {
  permissionCatalog = catalog;
  const column = (resource.columns ?? []).find((candidate) => candidate.name === "permissions");
  if (!column) throw new Error("admin_roles has no permissions column to attach the catalog to");
  const components = (column as { components?: Record<string, { meta?: Record<string, unknown> }> })
    .components;
  for (const page of ["show", "create", "edit"] as const) {
    const target = components?.[page];
    // AdminForth passes its own readonly prop inconsistently, so the page states it.
    if (target) target.meta = { ...(target.meta ?? {}), catalog, readonly: page === "show" };
  }
}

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

// Only keys the code checks: the column's CHECK admits any string array, and an unchecked key looks granted but opens nothing.
export function validateGrants(
  adminforth: IAdminForth,
  submitted: unknown,
  actor?: unknown,
): { ok: true; permissions: string[] } | { ok: false; error: string } {
  if (submitted !== undefined && submitted !== null && !Array.isArray(submitted) &&
      typeof submitted !== "string") {
    return { ok: false, error: "Permissions must be a list of permission keys." };
  }
  const keys = grantsOf({ permissions: submitted });
  if (keys.includes(WILDCARD)) {
    return {
      ok: false,
      error:
        "Full access cannot be saved from the console; tick permissions instead.",
    };
  }
  const known = catalogKeys(catalogInputFromConfig(adminforth.config as never));
  const unknownKeys = [...new Set(keys.filter((key) => !known.has(key)))];
  if (unknownKeys.length > 0) {
    return {
      ok: false,
      error:
        `No such permission: ${unknownKeys.slice(0, 5).join(", ")}` +
        `${unknownKeys.length > 5 ? ` (and ${unknownKeys.length - 5} more)` : ""}.`,
    };
  }
  // The ceiling applies to roles too, or admin_roles:edit could raise the actor's own role.
  // `actor` is optional only for tests; both hooks pass it.
  if (actor !== undefined) {
    const beyond = amplification(permissionsOf(actor), keys);
    if (beyond.length > 0) {
      return {
        ok: false,
        error:
          "A role cannot be given permissions your own role does not hold: " +
          `${beyond.slice(0, 4).join(", ")}${beyond.length > 4 ? ` (and ${beyond.length - 4} more)` : ""}.`,
      };
    }
  }

  return { ok: true, permissions: [...new Set(keys)].sort() };
}

const summariseGrants: AfterDataSourceResponseFunction = async ({ response, adminforth }) => {
  const rows: Record<string, unknown>[] = Array.isArray(response) ? response : [];
  if (rows.length === 0) return { ok: true };
  const total = catalogKeys(catalogInputFromConfig(adminforth.config as never)).size;
  for (const row of rows) {
    row.summary = roleSummary(row as { permissions?: unknown }, total);
  }
  return { ok: true };
};

const resource = {
  dataSource: "maindb",
  table: "admin_roles",
  resourceId: "admin_roles",
  label: "Roles",
  recordLabel: (r) => `${r.label || r.name}`,
  options: {
    defaultSort: { columnName: "created_at", direction: "asc" },
    listPageSize: 25,
    fieldGroups: [
      { groupName: "Role", columns: ["name", "label", "summary", "created_at"] },
      { groupName: "Permissions", columns: ["permissions"], noTitle: true },
    ],
    showFieldGroups: [
      { groupName: "Role", columns: ["label", "name", "created_at"] },
      { groupName: "Permissions", columns: ["permissions"], noTitle: true },
    ],
  },
  columns: [
    {
      name: "name",
      label: "Role name",
      primaryKey: true,
      required: { create: true },
      type: AdminForthDataTypes.STRING,
      // Not editable: the name is the key every account and audit row refers to.
      showIn: { edit: false },
      editingNote: {
        create: "Lower-case letters, digits and underscores. Cannot be changed later.",
      },
      validation: [
        {
          regExp: "^[a-z][a-z0-9_]{1,63}$",
          message: "Start with a letter; lower-case letters, digits and underscores only.",
        },
      ],
    },
    {
      name: "label",
      label: "Description",
      required: true,
      type: AdminForthDataTypes.STRING,
      editingNote: { create: "One line, shown on the Users page." },
    },
    {
      name: "permissions",
      label: "Permissions",
      type: AdminForthDataTypes.JSON,
      // Must show on create, or AdminForth refuses the value as "restricted from creation".
      showIn: { show: true, list: false, filter: false, edit: true, create: true },
      components: {
        show: { file: "@@/RolePermissions.vue", meta: {} },
        create: { file: "@@/RolePermissions.vue", meta: {} },
        edit: { file: "@@/RolePermissions.vue", meta: {} },
      },
    },
    {
      name: "summary",
      label: "Grants",
      type: AdminForthDataTypes.STRING,
      virtual: true,
      showIn: { list: true, show: false, edit: false, create: false, filter: false },
    },
    {
      name: "created_at",
      label: "Created",
      type: AdminForthDataTypes.DATETIME,
      showIn: { list: false, filter: false, edit: false, create: false },
      fillOnCreate: () => new Date().toISOString(),
    },
  ],
  hooks: {
    list: { afterDatasourceResponse: summariseGrants },
    create: {
      beforeSave: async ({
        record,
        adminUser,
        adminforth,
      }: {
        record: any;
        adminUser: AdminUser;
        adminforth: IAdminForth;
      }) => {
        // The next start would fill it with seed grants, and hand them to any account put in it meanwhile.
        if (record.label === SEED_PLACEHOLDER_LABEL) {
          return { ok: false, error: "That description is reserved for roles the console fills on start. Write another." };
        }
        const validated = validateGrants(adminforth, record.permissions, adminUser);
        if (!validated.ok) return validated;
        record.permissions = validated.permissions;

        const recorded = await guardWithAudit(auditSink(adminforth), {
          adminUser,
          action: "admin_roles.create",
          targetType: "admin_role",
          targetId: record.name,
          after: { label: record.label, permissions: record.permissions },
        });
        if (!recorded.ok) return recorded;
        return { ok: true };
      },
    },
    edit: {
      beforeSave: async ({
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
        // A saved placeholder is the administrator's: the boot fill must never touch it again.
        if ((updates.label ?? oldRecord.label) === SEED_PLACEHOLDER_LABEL) updates.label = RETIRED_PLACEHOLDER_LABEL;
        if (updates.permissions !== undefined) {
          const validated = validateGrants(adminforth, updates.permissions, adminUser);
          if (!validated.ok) return validated;
          updates.permissions = validated.permissions;

          const refusal = await refuseIfLastAdministrator(
            accountsView(adminforth),
            { role: { name: oldRecord.name, permissions: updates.permissions } },
            `Saving role "${oldRecord.name}"`,
          );
          if (refusal) return refusal;
        }

        return guardWithAudit(auditSink(adminforth), {
          adminUser,
          action: "admin_roles.edit",
          targetType: "admin_role",
          targetId: oldRecord.name,
          before: { label: oldRecord.label, permissions: grantsOf(oldRecord) },
          after: updates,
          metadata: { changed_fields: Object.keys(updates) },
        });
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
        // The ceiling: a deleted seeded role comes back on the next start holding its seed grants.
        const seed = seedRoleGrants(catalogInputFromConfig(adminforth.config as never))
          .find((role) => role.name === record.name);
        const beyond = amplification(permissionsOf(adminUser), seed?.permissions ?? []);
        if (beyond.length > 0) {
          return {
            ok: false,
            error:
              `Deleting role "${record.name}" needs permissions your own role does not hold: ` +
              `${beyond.slice(0, 4).join(", ")}${beyond.length > 4 ? ` (and ${beyond.length - 4} more)` : ""}.`,
          };
        }

        // The foreign key refuses this too, but with a message the operator cannot act on.
        const holders = await adminforth
          .resource("admin_users")
          .list(
            [{ field: "role", operator: AdminForthFilterOperators.EQ, value: record.name }],
            5,
            0,
            [],
            ["id"],
          );
        if (holders.length > 0) {
          return {
            ok: false,
            error: `${holders.length === 5 ? "At least 5" : holders.length} account(s) hold "${record.name}". Move them to another role first.`,
          };
        }

        return guardWithAudit(auditSink(adminforth), {
          adminUser,
          action: "admin_roles.delete",
          targetType: "admin_role",
          targetId: record.name,
          before: { label: record.label, permissions: grantsOf(record) },
        });
      },
    },
  },
} as AdminForthResourceInput;

export default resource;

/** Exposed for the test that checks the editor was handed a catalog at boot. */
export function attachedCatalog(): CatalogSection[] {
  return permissionCatalog;
}
