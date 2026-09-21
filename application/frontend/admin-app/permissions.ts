/**
 * The console's permission vocabulary, and the four seams that enforce it.
 *
 * WHAT MOVED, AND WHAT DID NOT. Until version 19 this file was roles.ts: three
 * role names, ten action names and a compile-time matrix between them. The
 * GRANT is now a row -- `admin_roles.permissions`, a jsonb array of the keys
 * below, editable by a security_admin from the console. The VOCABULARY stayed
 * here, because a key means something only where some line of code asks for
 * it: `wallets:list` matters because the wallets resource's list gate reads it.
 * A catalog table would invite rows that grant nothing and, in the console this
 * was modelled on, is itself editable by anyone who can reach its URL.
 *
 * So the catalog is DERIVED, by catalogOf() below, from the console's own
 * registered configuration. Two consequences are the point of the design: a
 * resource added next year appears in the permission matrix the day it is
 * registered, and a permission the UI can tick is one the code actually checks.
 *
 * FOUR NAMESPACES:
 *   <resourceId>:<action>        a resource's list/show/filter/create/edit/delete
 *   page:<path>                  a console page that is not a resource
 *   custom:<door>                a backend door the console proxies
 *   field:<resourceId>.<column>  a column whose value is withheld without it
 * and `*`, which is every key there is -- see WILDCARD.
 *
 * FAIL CLOSED, EVERYWHERE. A session with no permissions array, a role name
 * with no row, a row whose jsonb is the wrong shape, a key the vocabulary no
 * longer contains: each resolves to "no", never to "unknown" and never to a
 * default. permissions.test.ts pins every one of those arms.
 */

/**
 * The six things AdminForth gates per resource -- but not equally, and the
 * difference is worth stating because a permission matrix invites you to read
 * every cell as the same kind of promise.
 *
 * FIVE ARE ENFORCED SERVER-SIDE. `checkAccess(AllowedActionsEnum.<action>)`
 * appears in restApi.js for list (twice), show, create, edit and delete, so
 * withholding one of those refuses the request whatever the browser sends.
 *
 * `filter` IS NOT. The enum has the member and the SPA hides the filter control
 * without it, but no server-side call site checks it, so a withheld `filter` is
 * a UI affordance and not a boundary. That is tolerable only because filtering
 * cannot reach past `list`: it narrows rows the role may already read, and the
 * columns it must NOT be able to interrogate are withheld by their own `field:`
 * key and enforced by the query guard below, on the list, show and foreign-key
 * dropdown paths alike.
 *
 * Enforcing it here was considered and rejected: AdminForth's own show path
 * sends a primary-key filter internally, so a blanket "no filters without
 * `<id>:filter`" refusal would break the show page for every role that lacks
 * the key -- a real regression bought for no real protection.
 */
export const RESOURCE_ACTIONS = ["list", "show", "filter", "create", "edit", "delete"] as const;

export type ResourceAction = (typeof RESOURCE_ACTIONS)[number];

/** The three actions that change a row, as opposed to reading one. */
export const MUTATING_ACTIONS: readonly ResourceAction[] = ["create", "edit", "delete"];

/**
 * Every key, held at once.
 *
 * A fresh deployment has one account, minted at first boot. Were its role an
 * enumerated list, every key added afterwards -- every resource, every door --
 * would be missing from it, and the first administrator would be locked out of
 * the doors nobody else can open. That is not hypothetical: it is the state the
 * console this was modelled on boots into. The role editor expands `*` into an
 * explicit list the first time a human saves it, so this is a starting point
 * rather than a standing exemption, and roleSummary() labels it plainly.
 */
export const WILDCARD = "*";

export type PermissionKey = string;

/** How loudly the matrix should mark a cell. */
export type PermissionRisk = "normal" | "high";

export interface Door {
  /** The `custom:` key, without its prefix. */
  readonly door: string;
  readonly label: string;
  readonly description: string;
  readonly risk: PermissionRisk;
}

/**
 * The backend doors the console proxies, each one a route that reaches past the
 * read model into the API under the console's service key.
 *
 * `reference.read` is the odd one and is deliberately not per-screen: networks,
 * coins, rates and chain logos are consumed by the Rates page, the wallet
 * balance panel, the withdrawal form, the token dialog and the confirmation
 * policy panel alike. Binding that feed to any one screen's key would mean a
 * role that holds Wallets but not Rates renders a balance panel with no fiat
 * value in it, for a reason nothing on screen explains. It is one key, and
 * every role that can see anything holds it.
 */
export const DOORS: readonly Door[] = [
  {
    door: "reference.read",
    label: "Reference data",
    description: "Networks, coins, market rates and chain logos — the feeds every screen reads.",
    risk: "normal",
  },
  {
    door: "blockchains.configure",
    label: "Configure networks and assets",
    description: "Admit a network, list or enable a token.",
    risk: "high",
  },
  {
    door: "rate_sources.configure",
    label: "Suspend or restore a rate source",
    description: "Decides which market-data providers a valuation may come from.",
    risk: "high",
  },
  {
    door: "confirmation_policy.configure",
    label: "Set a confirmation policy",
    description:
      "How many confirmations a deposit needs before customer money counts as final. Lowering it releases funds a reorg can still take back.",
    risk: "high",
  },
  {
    door: "withdrawals.create",
    label: "Queue a withdrawal",
    description: "Moves money out of the treasury.",
    risk: "high",
  },
  {
    door: "sweeps.run",
    label: "Run a sweep",
    description: "Opens a consolidation session, or gates an asset for sweeping.",
    risk: "high",
  },
];

export interface SensitiveField {
  readonly resourceId: string;
  readonly column: string;
  readonly label: string;
  readonly risk: PermissionRisk;
}

/**
 * Columns whose value is withheld from a role that does not hold their key.
 *
 * Holding the permission means you SEE the column. The console this was
 * modelled on inverts that -- there, holding the permission HIDES the field --
 * which reads backwards in a matrix where every other tick grants something.
 *
 * Only declared columns are gated. The alternative, deny-by-default over every
 * column of every resource, means a column added next week is invisible until
 * somebody notices and grants it: data that silently disappears is worse than
 * data that was never hidden. So this list is the whole surface, and adding to
 * it is a deliberate act.
 */
export const SENSITIVE_FIELDS: readonly SensitiveField[] = [
  {
    resourceId: "withdrawals",
    column: "destination_address",
    label: "Destination address",
    risk: "high",
  },
  { resourceId: "withdrawals", column: "destination_tag", label: "Destination tag", risk: "high" },
  { resourceId: "withdrawals", column: "destination_memo", label: "Destination memo", risk: "high" },
  { resourceId: "wallets", column: "address", label: "Wallet address", risk: "high" },
  { resourceId: "deposit_wallets", column: "address", label: "Deposit address", risk: "high" },
  {
    resourceId: "wallet_transactions",
    column: "sender_address",
    label: "Sender address",
    risk: "high",
  },
  {
    resourceId: "wallet_transactions",
    column: "recipient_address",
    label: "Recipient address",
    risk: "high",
  },
  {
    resourceId: "chain_transactions",
    column: "sender_address",
    label: "Sender address",
    risk: "high",
  },
  {
    resourceId: "chain_transactions",
    column: "recipient_address",
    label: "Recipient address",
    risk: "high",
  },
  // The audit trail is the back door through every gate above it. A console
  // mutation records what was asked for, so `after_state` on an
  // admin_console.withdrawals.create row carries the destination address
  // verbatim -- the single highest-risk column in this list -- and
  // `admin_roles.edit` rows carry a role's whole grant list. redactSecrets
  // masks only TOP-LEVEL keys matching a secret-ish name, and `destination` is
  // neither. Without these three keys, withholding a column from a role and
  // then letting that role open Audit Events is theatre.
  //
  // The split this produces is the one an auditor actually wants: WHO did WHAT
  // to WHICH object and WHEN stays readable to anybody holding
  // audit_events:show; the payload needs a key of its own.
  { resourceId: "audit_events", column: "before_state", label: "Recorded before-state", risk: "high" },
  { resourceId: "audit_events", column: "after_state", label: "Recorded after-state", risk: "high" },
  { resourceId: "audit_events", column: "metadata", label: "Recorded metadata", risk: "high" },
];

export function resourceKey(resourceId: string, action: ResourceAction): PermissionKey {
  return `${resourceId}:${action}`;
}

/**
 * The weakest of the four namespaces, and it is worth being blunt about it.
 *
 * A `page:` key decides whether the sidebar shows the entry, and nothing else.
 * A custom page is a vue-router route with no server-side gate, so typing the
 * URL still reaches it; what protects a page is the gate on the data it
 * fetches. For the Rates page that is `custom:reference.read`, which every role
 * that can see anything holds -- so `page:/rates` is navigation, not
 * authorization. A page that needs to be genuinely private needs its own
 * `custom:` door on the routes behind it.
 */
export function pageKey(path: string): PermissionKey {
  return `page:${path}`;
}

export function doorKey(door: string): PermissionKey {
  return `custom:${door}`;
}

export function fieldKey(resourceId: string, column: string): PermissionKey {
  return `field:${resourceId}.${column}`;
}

/**
 * The keys a role row holds, as stored.
 *
 * The column is jsonb and its CHECK admits only an array of non-empty strings,
 * so a row that reaches here wrong is a row written by something other than
 * this console -- or a row read through a connector that hands jsonb back as
 * text, which the postgres connector does for some column shapes. Both are
 * handled by parsing defensively rather than by trusting the type.
 */
export function grantsOf(role: { permissions?: unknown } | null | undefined): PermissionKey[] {
  const raw = role?.permissions;
  const list = typeof raw === "string" ? safeParseArray(raw) : raw;
  if (!Array.isArray(list)) return [];
  return list.filter((key): key is string => typeof key === "string" && key.length > 0);
}

function safeParseArray(value: string): unknown {
  try {
    return JSON.parse(value);
  } catch {
    return null;
  }
}

/**
 * The permissions of the signed-in human, as the authorize hook resolved them.
 *
 * An absent or malformed array is an empty set: a session that somehow reached
 * a gate without passing the hook holds nothing, rather than holding whatever
 * the default happens to be.
 */
export function permissionsOf(adminUser: unknown): ReadonlySet<PermissionKey> {
  const raw = (adminUser as { permissions?: unknown } | null | undefined)?.permissions;
  if (!Array.isArray(raw)) return new Set();
  return new Set(raw.filter((key): key is string => typeof key === "string" && key.length > 0));
}

export function can(granted: ReadonlySet<PermissionKey>, key: PermissionKey): boolean {
  return granted.has(WILDCARD) || granted.has(key);
}

/** `can` against a session rather than against a resolved set. */
export function sessionCan(adminUser: unknown, key: PermissionKey): boolean {
  return can(permissionsOf(adminUser), key);
}

/**
 * An `allowedActions` entry bound to one key. AdminForth calls it per request
 * with the authenticated session, so the check is on the session and a role
 * edit takes effect on the requester's next click -- `verify` reloads the user
 * row from the database on every authorized request, and the hook reloads the
 * role row behind it.
 */
export function allowedFor(key: PermissionKey) {
  return async ({ adminUser }: { adminUser: unknown }): Promise<boolean> => sessionCan(adminUser, key);
}

/** A `showIn` / `backendOnly` pair for one sensitive column. */
export function fieldVisibility(resourceId: string, column: string) {
  const key = fieldKey(resourceId, column);
  return {
    /** True when the value must not leave the server. */
    backendOnly: ({ adminUser }: { adminUser: unknown }) => !sessionCan(adminUser, key),
    /** True when the column may be rendered. */
    visible: ({ adminUser }: { adminUser: unknown }) => sessionCan(adminUser, key),
  };
}

/**
 * The whole column patch for a sensitive column: spread it into the column
 * definition.
 *
 * TWO GATES, not one, and both are needed. `showIn` decides whether the column
 * is rendered -- without it the screen shows a header over an empty cell, which
 * reads as missing data rather than as withheld data. `backendOnly` decides
 * whether the value is SENT, and it is the one that matters: a `showIn` on its
 * own leaves the address sitting in the JSON payload behind the page, which is
 * what AdminForth's own security page warns about.
 *
 * `base` restates where the column appeared BEFORE it was gated -- passing
 * `{ list: false }` keeps it off the list page for everybody, gated or not --
 * so adding a gate never widens where a column shows up.
 */
export function sensitiveColumn(
  resourceId: string,
  column: string,
  base: Partial<Record<"list" | "show" | "filter", boolean>> = {},
) {
  const { backendOnly, visible } = fieldVisibility(resourceId, column);
  const showIn: Record<string, unknown> = {};
  for (const page of ["list", "show", "filter"] as const) {
    showIn[page] = base[page] === false ? false : visible;
  }
  return { backendOnly, showIn };
}

/* ------------------------------------------------------------------ *
 * Resolution: the one read per request that turns a role name into a
 * set of keys.
 * ------------------------------------------------------------------ */

/** The slice of the roles table resolution needs, so it is testable without one. */
export interface RoleStore {
  get(name: string): Promise<{ permissions?: unknown } | null>;
}

/**
 * The keys a role holds, read fresh.
 *
 * NO CACHE, deliberately. AdminForth already reloads the account row from the
 * database on every authorized request (auth.verify -> getUserByPk), so this
 * adds a second small read to a request that was already making one, and in
 * exchange a permission edit takes effect on the holder's next click. The
 * console this was modelled on caches the resolved set for 30 seconds and does
 * not invalidate it when a role is edited through its own CRUD pages, so a
 * grant that has been taken away keeps working for an interval nobody can
 * predict. For a handful of console operators that trade is not worth making.
 *
 * A role name that resolves to no row yields no permissions. The foreign key
 * makes that unreachable from the console; a row edited directly in the
 * database is the case this covers, and it fails closed.
 */
export async function permissionsForRole(store: RoleStore, role: unknown): Promise<PermissionKey[]> {
  if (typeof role !== "string" || role.length === 0) return [];
  const row = await store.get(role);
  return grantsOf(row);
}

/**
 * The authorize hook itself, as a function a test can call.
 *
 * This is the ONE place a role name becomes a permission set, so every gate in
 * the console is downstream of it -- and while it lived inline in index.ts's
 * config object no test could reach it, which means a version of it that
 * attached `["*"]` to every session would have passed the whole suite. It takes
 * the store as a parameter for the same reason bootstrapAdmin.ts does.
 *
 * It never denies: a role with no grants reaches a console with nothing in it,
 * which is the honest rendering of an account that may do nothing. Refusing
 * the session instead would log the human out of the screen that could have
 * told them why.
 */
export function permissionResolvingHook(storeFor: (adminforth: unknown) => RoleStore) {
  return async (context?: {
    adminUser?: unknown;
    adminforth?: unknown;
  }): Promise<{ allowed: boolean }> => {
    const adminUser = context?.adminUser;
    const adminforth = context?.adminforth;
    // No context is nothing to resolve against, and a session that reaches a
    // gate with no permissions attached holds none: the fail-closed answer.
    if (!adminUser || !adminforth) return { allowed: true };
    (adminUser as { permissions?: PermissionKey[] }).permissions = await permissionsForRole(
      storeFor(adminforth),
      (adminUser as { dbUser?: { role?: unknown } }).dbUser?.role,
    );
    return { allowed: true };
  };
}

/* ------------------------------------------------------------------ *
 * The boot seams: every resource action and every sidebar entry, bound
 * to a key in one place instead of resource by resource.
 * ------------------------------------------------------------------ */

/**
 * Bind every resource action to its key.
 *
 * Done centrally, and applied to the configuration BEFORE AdminForth validates
 * it, because the property worth having is exhaustiveness: a resource added
 * later is gated the day it is registered, by whoever adds it, without them
 * having to know this file exists. A resource file that declares an action
 * `false` keeps it off -- that is a table the console cannot write at all, not
 * a permission question -- and everything else, including the actions a
 * resource says nothing about and AdminForth would default to allowed, becomes
 * a key somebody has to hold.
 *
 * This deliberately REPLACES any gate a resource declared for itself. Two
 * places deciding one action is how the console ended up with a Vue component
 * comparing role strings next to a matrix that had already decided.
 */
export function withPermissionGates<T extends ResourceShape>(resources: readonly T[]): T[] {
  return resources.map((resource) => {
    const declared = resource.options?.allowedActions ?? {};
    const id = resourceIdOf(resource);
    if (id === "") throw new Error("a resource has neither resourceId nor table, so it cannot be gated");
    const allowedActions: Record<string, unknown> = {};
    for (const action of RESOURCE_ACTIONS) {
      allowedActions[action] =
        declared[action] === false ? false : allowedFor(resourceKey(id, action));
    }
    return {
      ...resource,
      options: { ...(resource.options ?? {}), allowedActions },
      ...withSensitiveQueryGuard(resource, id),
      ...withForeignDropdownGuard(resource),
    } as T;
  });
}

/**
 * Refuses a filter or a sort that names a column the session may not read.
 *
 * WHY THIS IS NEEDED AT ALL, given that the column is already withheld. A
 * withheld VALUE is not a withheld ANSWER: `filter__destination_address__eq=T…`
 * comes back with the matching row or without it, and that is a yes/no oracle
 * over a column the role was not given. AdminForth does check filtered columns
 * against `backendOnly` -- but only on `/aggregate` (restApi.js:1591); the list
 * path, `/get_resource_data`, checks the raw-SQL filters and nothing else.
 *
 * Sorting is the same leak with more bandwidth: ordering by a hidden column
 * ranks every row by a value the role cannot see.
 *
 * Installed here rather than per resource for the reason the action gates are:
 * a resource that declares a sensitive column gets the guard by construction,
 * and a resource that declares none is untouched.
 */
function sensitiveQueryGuard(id: string, mode: "refuse" | "strip" = "refuse") {
  const guarded = SENSITIVE_FIELDS.filter((field) => field.resourceId === id);
  if (guarded.length === 0) return null;

  return async ({ query, adminUser }: { query?: unknown; adminUser?: unknown }) => {
    const hidden = guarded
      .filter((field) => !sessionCan(adminUser, fieldKey(field.resourceId, field.column)))
      .map((field) => field.column);
    if (hidden.length === 0) return { ok: true };

    const named = new Set<string>();
    const walk = (node: unknown): void => {
      if (!node || typeof node !== "object") return;
      if (Array.isArray(node)) {
        node.forEach(walk);
        return;
      }
      const entry = node as { field?: unknown; rightField?: unknown; subFilters?: unknown };
      if (typeof entry.field === "string") named.add(entry.field);
      if (typeof entry.rightField === "string") named.add(entry.rightField);
      walk(entry.subFilters);
    };
    const request = (query ?? {}) as { filters?: unknown; sort?: unknown };
    walk(request.filters);
    walk(request.sort);

    const offending = hidden.filter((column) => named.has(column));
    if (offending.length === 0) return { ok: true };

    // STRIP, for the one caller that cannot be told "no". On
    // /get_resource_foreign_data the hook loop runs inside
    // `new Promise(async (resolve) => ...)` and answers an error with
    // `return { error }` -- returning from the executor without calling
    // resolve(), so the promise never settles and the request hangs until the
    // client gives up (restApi.js:1675-1697; `throw` there hangs for the same
    // reason). Refusing is therefore unavailable on that path, and a hung
    // request is its own defect. So the offending filter and sort are removed
    // and the query proceeds as if they had not been sent: the dropdown answers
    // in its default order, which is exactly what a caller with no business
    // naming the column would have got anyway. Nothing about the column leaks,
    // because nothing about the column is used.
    if (mode === "strip") {
      const prune = (node: unknown): unknown => {
        if (Array.isArray(node)) {
          return node.map(prune).filter((entry) => entry !== null);
        }
        if (!node || typeof node !== "object") return node;
        const entry = node as { field?: unknown; rightField?: unknown; subFilters?: unknown };
        const names = [entry.field, entry.rightField].filter(
          (value): value is string => typeof value === "string",
        );
        if (names.some((name) => offending.includes(name))) return null;
        if (entry.subFilters !== undefined) {
          return { ...entry, subFilters: prune(entry.subFilters) };
        }
        return entry;
      };
      // Only the offending nodes go: an earlier hook's injected filter is a
      // fence, not a convenience, and wiping the array wholesale would drop it.
      const target = query as { filters?: unknown; sort?: unknown };
      if (target.filters !== undefined) target.filters = prune(target.filters);
      if (target.sort !== undefined) target.sort = prune(target.sort);
      return { ok: true };
    }

    return {
      ok: false,
      error: `Your role may not filter or sort by ${offending.join(", ")}.`,
    };
  };
}

function withSensitiveQueryGuard<T extends ResourceShape>(resource: T, id: string) {
  const guard = sensitiveQueryGuard(id);
  if (!guard) return {};

  // beforeDatasourceRequest accepts an array in the input configuration
  // (configValidator.js:814), so whatever the resource declared runs first and
  // this is appended rather than replacing it -- wallet_transactions' network
  // fence is one of those and is load bearing.
  const existing = (resource as { hooks?: Record<string, { beforeDatasourceRequest?: unknown }> }).hooks ?? {};
  const compose = (phase: "list" | "show") => ({
    ...(existing[phase] ?? {}),
    beforeDatasourceRequest: [
      ...(Array.isArray(existing[phase]?.beforeDatasourceRequest)
        ? (existing[phase]?.beforeDatasourceRequest as unknown[])
        : existing[phase]?.beforeDatasourceRequest
          ? [existing[phase]?.beforeDatasourceRequest]
          : []),
      guard,
    ],
  });

  return { hooks: { ...existing, list: compose("list"), show: compose("show") } };
}

/**
 * The same guard, on the foreign-key dropdown -- which is a second way in.
 *
 * `/get_resource_foreign_data` does NOT run the target resource's `list` hooks,
 * so the guard above never saw it. It runs `interpretResource` and
 * `checkAccess(list)` against the SOURCE resource (restApi.js:1667-1671), then
 * applies the caller's `filters` and `sort` to the TARGET -- and the only hook
 * it offers is `column.foreignResource.hooks.dropdownList`
 * (restApi.js:1675-1678), declared on the source column but running against the
 * target's data.
 *
 * That gap was a working oracle, not a theoretical one. From the seeded
 * `observer`, which holds no `field:` grant at all, 301 requests of the form
 * `{resourceId: "wallet_transactions", column: "chain_transaction_id",
 * filters: [{field: "sender_address", operator: "like", value: "<prefix>%"}]}`
 * recovered a withheld address one character at a time by asking whether the
 * result set was empty. Sorting leaks the same values with more bandwidth: the
 * returned order was exactly `ORDER BY sender_address`, checked against the
 * database row for row.
 *
 * So the guard is keyed on the TARGET's sensitive columns and installed on the
 * dropdown hook of every foreign-key column pointing at a resource that has
 * any -- by construction, like the others, so a foreign key added later is
 * covered the day it is added.
 */
function withForeignDropdownGuard<T extends ResourceShape>(resource: T) {
  const columns = (resource as { columns?: readonly unknown[] }).columns;
  if (!Array.isArray(columns)) return {};

  let guarded = false;
  const rewritten = columns.map((column) => {
    const entry = column as {
      foreignResource?: {
        resourceId?: string;
        polymorphicResources?: readonly { resourceId?: string | null }[];
        hooks?: { dropdownList?: { beforeDatasourceRequest?: unknown } };
      };
    };
    const foreign = entry.foreignResource;
    if (!foreign) return column;

    // Both shapes AdminForth accepts: a single target, or a polymorphic list
    // whose entries may carry a null resourceId (restApi.js:1672).
    const targets = foreign.resourceId
      ? [foreign.resourceId]
      : (foreign.polymorphicResources ?? [])
          .map((option) => option?.resourceId)
          .filter((value): value is string => typeof value === "string");

    const guards = targets
      .map((target) => sensitiveQueryGuard(target, "strip"))
      .filter((value): value is NonNullable<typeof value> => value !== null);
    if (guards.length === 0) return column;

    guarded = true;
    const existing = foreign.hooks?.dropdownList?.beforeDatasourceRequest;
    return {
      ...entry,
      foreignResource: {
        ...foreign,
        hooks: {
          ...(foreign.hooks ?? {}),
          dropdownList: {
            ...(foreign.hooks?.dropdownList ?? {}),
            beforeDatasourceRequest: [
              ...(Array.isArray(existing) ? existing : existing ? [existing] : []),
              ...guards,
            ],
          },
        },
      },
    };
  });

  return guarded ? { columns: rewritten } : {};
}

/**
 * Hide a sidebar entry the session cannot open.
 *
 * Until now nothing did this, so every role saw every entry -- including Users,
 * which then refused the click. A refusal after a navigation reads as a broken
 * console; an entry that is not there reads as a console that is not yours.
 *
 * A heading whose every following entry is hidden would otherwise sit over
 * nothing, so headings resolve to the visibility of the entries beneath them.
 */
export function withMenuVisibility<T extends MenuItemShape>(menu: readonly T[]): T[] {
  const keyOf = (item: MenuItemShape): PermissionKey | null => {
    if (item.resourceId) return resourceKey(item.resourceId, "list");
    if (item.path) return pageKey(item.path);
    return null;
  };

  const visibleFor = (item: MenuItemShape, adminUser: unknown): boolean => {
    const key = keyOf(item);
    if (key && !sessionCan(adminUser, key)) return false;
    if (item.children?.length) {
      return item.children.some((child) => visibleFor(child, adminUser));
    }
    return true;
  };

  return menu.map((item, index) => {
    if (item.type === "heading") {
      // Everything up to the next heading belongs to this one.
      const owned: MenuItemShape[] = [];
      for (let next = index + 1; next < menu.length; next += 1) {
        if (menu[next].type === "heading") break;
        owned.push(menu[next]);
      }
      return {
        ...item,
        visible: (adminUser: unknown) => owned.some((entry) => visibleFor(entry, adminUser)),
      } as T;
    }
    return {
      ...item,
      visible: (adminUser: unknown) => visibleFor(item, adminUser),
      ...(item.children?.length
        ? { children: withMenuVisibility(item.children as readonly MenuItemShape[]) }
        : {}),
    } as T;
  });
}

/* ------------------------------------------------------------------ *
 * The catalog: every key this console actually checks, grouped for the
 * matrix that edits them.
 * ------------------------------------------------------------------ */

export interface ResourceShape {
  /** AdminForth defaults this to `table` when a resource omits it. */
  readonly resourceId?: string;
  readonly table?: string;
  readonly label?: string;
  readonly options?: { readonly allowedActions?: Record<string, unknown> };
}

/**
 * The id a resource is addressed by, defaulting the way AdminForth defaults it.
 * The gates are installed before AdminForth ever sees the config, so the
 * default has to be applied here too or a resource that omits `resourceId`
 * would be gated under the empty string.
 */
export function resourceIdOf(resource: ResourceShape): string {
  return resource.resourceId ?? resource.table ?? "";
}

export interface CatalogSubject {
  /** The subject a matrix row stands for: a resource, a page, a door, a field. */
  readonly id: string;
  readonly label: string;
  readonly description?: string;
  /** Action id -> the key that grants it, or null where the action does not exist. */
  readonly cells: Readonly<Record<string, { key: PermissionKey; risk: PermissionRisk } | null>>;
}

export interface CatalogSection {
  readonly title: string;
  /** The columns of this section's table, in order. */
  readonly actions: readonly { readonly id: string; readonly label: string }[];
  readonly subjects: readonly CatalogSubject[];
}

/** The single column of the sections whose subjects are not resources. */
const ACCESS_COLUMN = [{ id: "access", label: "Allowed" }] as const;

const RESOURCE_COLUMNS = RESOURCE_ACTIONS.map((action) => ({
  id: action,
  label: action[0].toUpperCase() + action.slice(1),
}));

/**
 * Which of a resource's six actions are gateable.
 *
 * A resource that declares an action `false` has turned it off for everybody --
 * `edit: false` on a read-model view is not a permission question, it is a
 * table the console cannot write at all -- so no key exists for it and the
 * matrix offers no cell. Anything else is gateable, including the actions a
 * resource says nothing about, which AdminForth defaults to allowed and which
 * this console therefore has to decide.
 */
export function gateableActions(resource: ResourceShape): ResourceAction[] {
  const declared = resource.options?.allowedActions ?? {};
  return RESOURCE_ACTIONS.filter((action) => declared[action] !== false);
}

/**
 * High risk is what writes. Reading a screen is recoverable; creating a coin,
 * editing a role or deleting an account is the cell somebody should hesitate
 * over, and the matrix marks it.
 */
function resourceRisk(action: ResourceAction): PermissionRisk {
  return MUTATING_ACTIONS.includes(action) ? "high" : "normal";
}

export interface CatalogInput {
  readonly resources: readonly ResourceShape[];
  /** resourceId or page path -> the sidebar heading it sits under. */
  readonly groups: ReadonlyMap<string, string>;
  readonly pages: readonly { readonly path: string; readonly label: string }[];
}

/**
 * The matrix, section by section, derived from the live configuration.
 *
 * Resources are grouped by the sidebar heading they appear under, so the editor
 * reads in the same order as the console it governs. A resource that is not in
 * the menu -- registered but reachable only by URL -- lands in "Other" rather
 * than being dropped, because an ungrouped resource is exactly the one whose
 * permissions nobody has thought about.
 */
export function catalogOf(input: CatalogInput): CatalogSection[] {
  const byGroup = new Map<string, CatalogSubject[]>();

  for (const resource of input.resources) {
    const id = resourceIdOf(resource);
    const actions = gateableActions(resource);
    if (id === "" || actions.length === 0) continue;
    const cells: Record<string, { key: PermissionKey; risk: PermissionRisk } | null> = {};
    for (const action of RESOURCE_ACTIONS) {
      cells[action] = actions.includes(action)
        ? { key: resourceKey(id, action), risk: resourceRisk(action) }
        : null;
    }
    const group = input.groups.get(id) ?? "Other";
    const subjects = byGroup.get(group) ?? [];
    subjects.push({ id, label: resource.label ?? id, cells });
    byGroup.set(group, subjects);
  }

  // Sections follow the sidebar's own order, which is the order the groups
  // were first seen while walking the menu. Without this they come out in
  // resource-registration order, which put System above everything because the
  // users resource happens to be registered first.
  const menuOrder: string[] = [];
  for (const group of input.groups.values()) {
    if (!menuOrder.includes(group)) menuOrder.push(group);
  }
  const rank = (title: string) => {
    const at = menuOrder.indexOf(title);
    return at === -1 ? Number.MAX_SAFE_INTEGER : at;
  };

  const sections: CatalogSection[] = [...byGroup.entries()]
    .map(([title, subjects]) => ({ title, actions: RESOURCE_COLUMNS, subjects }))
    .sort((left, right) => rank(left.title) - rank(right.title));

  if (input.pages.length > 0) {
    sections.push({
      title: "Pages",
      actions: ACCESS_COLUMN,
      subjects: input.pages.map((page) => ({
        id: page.path,
        label: page.label,
        cells: { access: { key: pageKey(page.path), risk: "normal" } },
      })),
    });
  }

  sections.push({
    title: "Doors",
    actions: ACCESS_COLUMN,
    subjects: DOORS.map((door) => ({
      id: door.door,
      label: door.label,
      description: door.description,
      cells: { access: { key: doorKey(door.door), risk: door.risk } },
    })),
  });

  sections.push({
    title: "Sensitive fields",
    actions: ACCESS_COLUMN,
    subjects: SENSITIVE_FIELDS.map((field) => ({
      id: `${field.resourceId}.${field.column}`,
      label: `${field.label} — ${field.resourceId}`,
      description: "Withheld from a role that does not hold this key; the value never leaves the server.",
      cells: { access: { key: fieldKey(field.resourceId, field.column), risk: field.risk } },
    })),
  });

  return sections;
}

export interface MenuItemShape {
  readonly type?: string;
  /** AdminForth also admits a function here, which no grouping can read. */
  readonly label?: unknown;
  readonly resourceId?: string;
  readonly path?: string;
  readonly children?: readonly MenuItemShape[];
}

function labelOf(item: MenuItemShape): string | null {
  return typeof item.label === "string" && item.label.length > 0 ? item.label : null;
}

export interface ConsoleConfigShape {
  readonly resources?: readonly ResourceShape[];
  readonly menu?: readonly MenuItemShape[];
  readonly customization?: { readonly customPages?: readonly { readonly path?: string }[] };
}

/** "OPERATIONS" in the sidebar is "Operations" as a section title. */
function sectionTitle(heading: string): string {
  return heading.charAt(0).toUpperCase() + heading.slice(1).toLowerCase();
}

/**
 * The catalog's inputs, read off the live AdminForth configuration.
 *
 * Taking the groups from the sidebar rather than from a list of their own means
 * the editor reads in the same order as the console it governs, and a resource
 * moved between sections moves in both places at once. A resource registered
 * but absent from the menu -- reachable only by typing its URL -- lands in
 * "Other", which is exactly the resource whose permissions nobody has thought
 * about; dropping it instead would hide it from the matrix and leave it
 * ungrantable.
 *
 * Read at call time, not at boot, so a hook that validates a grant is always
 * measuring against the configuration actually running.
 */
export function catalogInputFromConfig(config: ConsoleConfigShape): CatalogInput {
  const groups = new Map<string, string>();
  const pageLabels = new Map<string, string>();

  const walk = (items: readonly MenuItemShape[], heading: string): void => {
    let current = heading;
    for (const item of items) {
      const label = labelOf(item);
      if (item.type === "heading") {
        current = label ? sectionTitle(label) : current;
        continue;
      }
      if (item.resourceId) groups.set(item.resourceId, current);
      if (item.path) {
        groups.set(item.path, current);
        if (label) pageLabels.set(item.path, label);
      }
      if (item.children?.length) {
        walk(item.children, label ? sectionTitle(label) : current);
      }
    }
  };
  walk(config.menu ?? [], "Other");

  const pages = (config.customization?.customPages ?? [])
    .map((page) => page.path)
    .filter((path): path is string => typeof path === "string" && path.length > 0)
    // A custom renderer for an existing resource keeps its resource grants.
    // It is not a second page operators must be granted access to separately.
    .filter((path) => !config.resources?.some((resource) => {
      const resourcePath = `/resource/${resource.resourceId ?? resource.table}`;
      return path === resourcePath || path.startsWith(`${resourcePath}/`);
    }))
    .map((path) => ({ path, label: pageLabels.get(path) ?? path }));

  return { resources: config.resources ?? [], groups, pages };
}

/** Every key in the catalog, flat. The set a stored grant is measured against. */
export function catalogKeys(input: CatalogInput): Set<PermissionKey> {
  const keys = new Set<PermissionKey>();
  for (const section of catalogOf(input)) {
    for (const subject of section.subjects) {
      for (const cell of Object.values(subject.cells)) {
        if (cell) keys.add(cell.key);
      }
    }
  }
  return keys;
}

/**
 * What a role holds, said in one line for a list page.
 *
 * `*` is named rather than counted: "62 permissions" for a wildcard role would
 * go stale the moment a resource is added, and would read as an enumeration
 * somebody had chosen.
 */
export function roleSummary(role: { permissions?: unknown } | null | undefined, total: number): string {
  const grants = grantsOf(role);
  if (grants.includes(WILDCARD)) return "Full access";
  if (grants.length === 0) return "No permissions";
  return `${grants.length} of ${total}`;
}
