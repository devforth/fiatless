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

/**
 * The roles table, and the matrix that edits it.
 *
 * A role's grants are a jsonb array of permission keys, and the only sane
 * editor for sixty of those is a grid of checkboxes, so the column's rendering
 * is handed to RolePermissions.vue on all three pages -- read-only on show,
 * editable on create and edit. The grid's shape (which sections, which
 * subjects, which key is behind which cell) is NOT fetched by the component: it
 * is derived from the live configuration at boot and handed over in the
 * column's `meta` by setPermissionCatalog below. One less endpoint, one less
 * loading state, and no way for the editor to disagree with the console it is
 * editing.
 *
 * WHAT THIS RESOURCE REFUSES, and why each refusal is here rather than in the
 * database:
 *
 *   - a key the catalog does not contain. The CHECK on the column admits any
 *     array of strings, because the vocabulary is code and the database cannot
 *     know it. A key that no code reads grants nothing, and a role holding one
 *     LOOKS granted in the matrix while the door stays shut -- so it is
 *     refused at the write, naming the key.
 *   - `*`. It exists for exactly one row, written by migration 19, so that a
 *     fresh deployment's first account is not locked out of doors built after
 *     it. Saving a role from the console writes the explicit list the grid
 *     shows, which is what makes the wildcard a starting point rather than a
 *     standing exemption.
 *   - a change that would leave nobody able to edit roles. See lockout.ts.
 */

let permissionCatalog: CatalogSection[] = [];

/**
 * Hand the boot-time catalog to the editor. Called once from index.ts, after
 * the resource list exists -- the catalog describes every resource including
 * this one, so it cannot be computed while this module is still being defined.
 */
export function setPermissionCatalog(catalog: CatalogSection[]): void {
  permissionCatalog = catalog;
  const column = (resource.columns ?? []).find((candidate) => candidate.name === "permissions");
  if (!column) throw new Error("admin_roles has no permissions column to attach the catalog to");
  const components = (column as { components?: Record<string, { meta?: Record<string, unknown> }> })
    .components;
  for (const page of ["show", "create", "edit"] as const) {
    const target = components?.[page];
    // The editor is the same file on all three pages; `readonly` is what tells
    // it which one it is. AdminForth's own `readonly` prop is passed by some
    // field renderers and not others, so the page is stated here rather than
    // inferred there.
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

/**
 * What the console is allowed to store, given what the code actually checks.
 *
 * The catalog is re-derived from the live configuration rather than read from
 * the boot-time copy above, so a validation refusal and the grid a human is
 * looking at can never come from two different configurations.
 */
export function validateGrants(
  adminforth: IAdminForth,
  submitted: unknown,
  actor?: unknown,
): { ok: true; permissions: string[] } | { ok: false; error: string } {
  if (submitted !== undefined && submitted !== null && !Array.isArray(submitted) &&
      typeof submitted !== "string") {
    return { ok: false, error: "Permissions must be a list of permission keys." };
  }
  // grantsOf handles both spellings the connector can hand back -- a jsonb
  // array, or the same array as text -- and drops anything that is not a
  // non-empty string.
  const keys = grantsOf({ permissions: submitted });
  if (keys.includes(WILDCARD)) {
    return {
      ok: false,
      error:
        "`*` cannot be saved from the console. It is the bootstrap grant on the seeded security_admin role; " +
        "tick the permissions this role should hold instead.",
    };
  }
  const known = catalogKeys(catalogInputFromConfig(adminforth.config as never));
  const unknownKeys = [...new Set(keys.filter((key) => !known.has(key)))];
  if (unknownKeys.length > 0) {
    return {
      ok: false,
      error:
        `No such permission: ${unknownKeys.slice(0, 5).join(", ")}` +
        `${unknownKeys.length > 5 ? ` (and ${unknownKeys.length - 5} more)` : ""}. ` +
        "The console grants only permissions its own code checks.",
    };
  }
  // THE CEILING, which belongs here and not only on the account resource.
  //
  // adminuser.ts refuses moving an account into a role stronger than the
  // actor's (refuseIfAmplifying, four call sites). Without the same rule here
  // that guard is one step of indirection away from useless: rather than move
  // an account up to a stronger role, hold `admin_roles:edit` and make the
  // account's OWN role stronger -- every catalog key at once, in one save. The
  // `*` refusal above does not stop it, because `*` is only shorthand for the
  // catalog and the catalog can be ticked by hand.
  //
  // Same rule, same function as the account path: you may not hand out, or
  // seize, a permission you do not hold. A `*` holder amplifies nothing and is
  // unaffected. `actor` is optional so the pure validator stays callable
  // without a session in tests; both hooks pass it.
  if (actor !== undefined) {
    const beyond = amplification(permissionsOf(actor), keys);
    if (beyond.length > 0) {
      return {
        ok: false,
        error:
          "A role cannot be given permissions your own role does not hold: " +
          `${beyond.slice(0, 4).join(", ")}${beyond.length > 4 ? ` (and ${beyond.length - 4} more)` : ""}. ` +
          "An account cannot hand out, or take over, more than it holds.",
      };
    }
  }

  return { ok: true, permissions: [...new Set(keys)].sort() };
}

/**
 * The list page's one-line answer to "what does this role hold", filled in
 * after the query because it is a count of a jsonb array and not a column.
 */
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
    // Every action is bound to `admin_roles:<action>` by withPermissionGates in
    // index.ts, the same as every other resource. Nothing is declared false:
    // creating, editing and deleting a role is the point of the table.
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
      // The name is the primary key and the value stored on every account that
      // holds it. Renaming would cascade (the foreign key says so) but the
      // console does not offer it: a role whose name changed under an operator
      // reading the audit trail is a worse problem than one badly named role.
      showIn: { edit: false },
      editingNote: {
        create: "Lower-case letters, digits and underscores, e.g. `finance`. Cannot be changed later.",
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
      editingNote: { create: "What this role is for, in one line — it is what the Users page shows." },
    },
    {
      name: "permissions",
      label: "Permissions",
      type: AdminForthDataTypes.JSON,
      // Shown on create so the create endpoint accepts the value: a column
      // hidden there is refused as "restricted from creation" (see coins.ts).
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
      type: AdminForthDataTypes.DATETIME,
      showIn: { edit: false, create: false },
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
        // The foreign key refuses this too, with ON DELETE RESTRICT, but a
        // console that reports "update or delete on table violates foreign key
        // constraint" has told the operator nothing they can act on.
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
