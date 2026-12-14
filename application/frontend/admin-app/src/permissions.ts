// Permission vocabulary and gates. Grants are admin_roles.permissions rows; anything missing or malformed fails closed.

// AdminForth enforces every action server-side except "filter" (UI only); field: keys and the query guard cover sensitive columns.
// A server gate on "filter" would also refuse AdminForth's own list filters: its refresh, defaultFilters, inline lists.
export const RESOURCE_ACTIONS = ["list", "show", "filter", "create", "edit", "delete"] as const;

export type ResourceAction = (typeof RESOURCE_ACTIONS)[number];

export const MUTATING_ACTIONS: readonly ResourceAction[] = ["create", "edit", "delete"];

/** Every key, including ones added later, so the first admin is never locked out of a new door. */
export const WILDCARD = "*";

export type PermissionKey = string;

export type PermissionRisk = "normal" | "high";

export interface Door {
  readonly door: string;
  readonly label: string;
  readonly description: string;
  readonly risk: PermissionRisk;
}

// reference.read feeds many screens (rates, balances, forms), so it is one key every role holds, not per-screen.
export const DOORS: readonly Door[] = [
  {
    door: "reference.read",
    label: "Reference data",
    description: "Networks, coins, market rates and chain logos — the feeds every screen reads.",
    risk: "normal",
  },
  {
    door: "balances.read",
    label: "Balances",
    description: "Balances, what can be paid out and what is arriving.",
    risk: "normal",
  },
  {
    door: "blockchains.configure",
    label: "Configure networks and assets",
    description: "Admit a network, list or enable a token, and turn a token's deposits or payouts on or off.",
    risk: "high",
  },
  {
    door: "rate_sources.configure",
    label: "Suspend or restore a rate source",
    description: "Decides which market-data providers a valuation may come from.",
    risk: "high",
  },
  {
    door: "coins.price_sources",
    label: "Edit a coin's price sources",
    description:
      "Which market each rate provider is asked for a coin's price. A wrong one prices the coin from another market.",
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
    door: "fee_policy.configure",
    label: "Set payout fee limits",
    description:
      "The most an EVM network's payouts and sweeps may spend in network fees. Higher limits pay more when fees spike.",
    risk: "high",
  },
  {
    door: "withdrawals.create",
    label: "Queue a payout",
    description: "Moves money out of the treasury.",
    risk: "high",
  },
  {
    door: "withdrawals.fail_consumed_nonce",
    label: "Fail a payout whose nonce was taken",
    description: "Ends an EVM payout another transaction replaced on chain; its amount and fee become available again.",
    risk: "high",
  },
  {
    door: "withdrawals.fail",
    label: "Fail a payout that can never be paid",
    description:
      "Ends a queued payout that was set aside or has waited over an hour, unless something it signed can still land; its amount and fee become available again.",
    risk: "high",
  },
  {
    door: "withdrawals.approve",
    label: "Approve or reject a payout that waits for approval",
    description:
      "Sends, or fails, a payout the install held over its limits or for a missing USD price. An approved payout goes out like any other.",
    risk: "high",
  },
  {
    door: "payout_limits.configure",
    label: "Set the payout approval and its limits",
    description: "Whether payouts wait for a person: off, over the USD limits, or always, and the limits themselves.",
    risk: "high",
  },
  {
    door: "payouts.release_repeated",
    label: "Send a payout an outside transfer seemed to pay",
    description:
      "Sends a payout held because a transfer made outside Fiatless moved its amount to its address, once checked that the transfer paid something else, and answers no to was this a payout when an outside transfer is acknowledged. A wrong release pays twice.",
    risk: "high",
  },
  {
    door: "payouts.hold",
    label: "Hold every payout send",
    description:
      "Stops every payout, sweep and gas top-up from being sent until released, for a backup or a drill. Payouts still queue.",
    risk: "high",
  },
  {
    door: "cases.resolve",
    label: "Close a payout's case",
    description:
      "Closes a payout's reconciliation case that waits for a person, as on chain or never landing. It moves no money.",
    risk: "high",
  },
  {
    door: "scanners.clear_halt",
    label: "Clear a halted network's scanner",
    description:
      "Lets a halted network's scanner read the block it stopped at again. It halts again if what stopped it is still there.",
    risk: "high",
  },
  {
    door: "sweeps.run",
    label: "Run a sweep",
    description: "Sweep now on a network, or an asset's sweep minimum.",
    risk: "high",
  },
  {
    door: "sweeps.interval",
    label: "Set the auto sweep interval",
    description: "How long Auto sweep waits after a network's last pass before it opens the next one.",
    risk: "normal",
  },
  {
    door: "treasury_incidents.acknowledge",
    label: "Acknowledge treasury incidents",
    description: "Closes the alert on a treasury movement made outside Fiatless; the ledger keeps the movement.",
    risk: "high",
  },
  {
    door: "lane_items.return",
    label: "Retry a set-aside item",
    description:
      "Tries again a payout, sweep, reconciliation case or history job that was set aside after the same failure five times in a row.",
    risk: "high",
  },
  {
    door: "treasury.count",
    label: "Count treasury money",
    description: "Credits money the treasury holds on chain that the ledger does not count yet, making it payable.",
    risk: "high",
  },
  {
    door: "treasury.rebind",
    label: "Start a halted network over",
    description:
      "Removes everything held about a network whose seed derives another treasury and binds it to this seed's. Coins on the chain stay where they are; only the old seed moves them.",
    risk: "high",
  },
  {
    door: "treasury.receive",
    label: "Top up the treasury",
    description:
      "Shows the treasury's address to send money to, and what is arriving there. Each address shown is audited.",
    risk: "high",
  },
  {
    door: "deposit_gaps.credit",
    label: "Credit a deposit gap",
    description:
      "Credits a customer with money their address holds on chain that no decoded deposit accounts for, and tells the merchant.",
    risk: "high",
  },
  {
    door: "unrequested_arrivals.decide",
    label: "Decide a payment's unrequested arrivals",
    description:
      "Accepts for each customer, or dismisses, what one payment left at customer addresses in an asset they did not request.",
    risk: "high",
  },
  {
    door: "webhooks.read",
    label: "See webhooks",
    description: "Webhook endpoints, their deliveries and which private addresses they may reach.",
    risk: "normal",
  },
  {
    door: "webhooks.manage",
    label: "Manage webhooks",
    description:
      "Add, change and disable webhook endpoints, rotate their signing secrets and send deliveries again. A new or rotated secret is shown to whoever asked for it.",
    risk: "high",
  },
  {
    door: "webhooks.private_addresses",
    label: "Let webhooks reach private addresses",
    description:
      "Turns Block private addresses off and on, and sets the private addresses webhooks may reach, this server's own network included.",
    risk: "high",
  },
  {
    door: "sessions.manage",
    label: "Revoke other users' sessions",
    description: "See where other accounts are signed in, and sign them out.",
    risk: "high",
  },
  {
    door: "twofa.reset",
    label: "Reset another user's two-factor sign-in",
    description:
      "Clears an account's authenticator and signs it out. Whoever next signs in with its password sets up a new one.",
    risk: "high",
  },
  {
    door: "assistant.use",
    label: "Ask the assistant",
    description: "A read-only assistant. Questions and the records it reads go to the configured AI provider.",
    risk: "high",
  },
];

export interface SensitiveField {
  readonly resourceId: string;
  readonly column: string;
  readonly label: string;
  readonly risk: PermissionRisk;
}

// Holding the key reveals the column. Only listed columns are gated: deny-by-default would silently hide new ones.
export const SENSITIVE_FIELDS: readonly SensitiveField[] = [
  {
    resourceId: "withdrawals",
    column: "destination_address",
    label: "Destination address",
    risk: "high",
  },
  { resourceId: "withdrawals", column: "destination_tag", label: "Destination tag", risk: "high" },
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
  { resourceId: "payments", column: "sender_address", label: "Payment sender", risk: "high" },
  { resourceId: "payments", column: "deposit_address", label: "Payment deposit address", risk: "high" },
  // Audit payloads repeat withheld values verbatim (e.g. withdrawal destinations), so they need their own keys.
  { resourceId: "audit_events", column: "before_state", label: "Recorded before-state", risk: "high" },
  { resourceId: "audit_events", column: "after_state", label: "Recorded after-state", risk: "high" },
  { resourceId: "audit_events", column: "metadata", label: "Recorded metadata", risk: "high" },
];

// No key reveals these, the wildcard included: declared backendOnly: true, and nobody may filter or sort by them.
export const SERVER_ONLY_FIELDS: readonly { readonly resourceId: string; readonly column: string }[] = [
  { resourceId: "admin_users", column: "password_hash" },
  { resourceId: "admin_users", column: "twofa_secret" },
  { resourceId: "admin_users", column: "password_change_required" },
  { resourceId: "admin_users", column: "first_password_expires_at" },
];

export function resourceKey(resourceId: string, action: ResourceAction): PermissionKey {
  return `${resourceId}:${action}`;
}

/** Navigation only: custom pages have no server-side gate, so private data needs a custom: door on its routes. */
export function pageKey(path: string): PermissionKey {
  return `page:${path}`;
}

// Whoever may change webhooks may see them: any one of these reads the Webhooks pages and their routes.
export const WEBHOOK_READ_KEYS: readonly PermissionKey[] = [
  "custom:webhooks.read",
  "custom:webhooks.manage",
  "custom:webhooks.private_addresses",
];

// Pages shown by the keys their own routes need (any one of them): no page: key, so no seeded role changes.
export const DOOR_GATED_PAGES: Readonly<Record<string, readonly PermissionKey[]>> = {
  "/receive": ["custom:treasury.receive"],
  "/payout-approval": ["custom:payout_limits.configure"],
  "/cases": ["outbound_reconciliation_cases:list", "outbound_canonical_reorg_cases:list", "deposit_gaps:list"],
  "/webhooks": WEBHOOK_READ_KEYS,
  "/webhooks/deliveries": WEBHOOK_READ_KEYS,
};

export function doorKey(door: string): PermissionKey {
  return `custom:${door}`;
}

export function fieldKey(resourceId: string, column: string): PermissionKey {
  return `field:${resourceId}.${column}`;
}

// The postgres connector returns some jsonb columns as text, so parse defensively.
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

export function permissionsOf(adminUser: unknown): ReadonlySet<PermissionKey> {
  const raw = (adminUser as { permissions?: unknown } | null | undefined)?.permissions;
  if (!Array.isArray(raw)) return new Set();
  return new Set(raw.filter((key): key is string => typeof key === "string" && key.length > 0));
}

export function can(granted: ReadonlySet<PermissionKey>, key: PermissionKey): boolean {
  return granted.has(WILDCARD) || granted.has(key);
}

export function sessionCan(adminUser: unknown, key: PermissionKey): boolean {
  return can(permissionsOf(adminUser), key);
}

export function allowedFor(key: PermissionKey) {
  return async ({ adminUser }: { adminUser: unknown }): Promise<boolean> => sessionCan(adminUser, key);
}

export function fieldVisibility(resourceId: string, column: string) {
  const key = fieldKey(resourceId, column);
  return {
    backendOnly: ({ adminUser }: { adminUser: unknown }) => !sessionCan(adminUser, key),
    visible: ({ adminUser }: { adminUser: unknown }) => sessionCan(adminUser, key),
  };
}

// backendOnly keeps the value out of the payload (showIn alone would still send it);
// `base` keeps a column hidden where it was hidden before, so gating never widens it.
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

// Who acted (an admin's email), on a show page only: for whoever may read the audit log, which names them anyway.
export function actorColumn() {
  const visible = ({ adminUser }: { adminUser: unknown }) => sessionCan(adminUser, "audit_events:list");
  const showIn: Record<string, unknown> = { show: visible, list: false, filter: false };
  return { backendOnly: ({ adminUser }: { adminUser: unknown }) => !visible({ adminUser }), showIn };
}

export interface RoleStore {
  get(name: string): Promise<{ permissions?: unknown } | null>;
}

// Uncached on purpose: a revoked grant must stop working on the holder's next request.
export async function permissionsForRole(store: RoleStore, role: unknown): Promise<PermissionKey[]> {
  if (typeof role !== "string" || role.length === 0) return [];
  const row = await store.get(role);
  return grantsOf(row);
}

// Never denies: a role with no grants gets an empty console, not a logout that explains nothing.
export function permissionResolvingHook(storeFor: (adminforth: unknown) => RoleStore) {
  return async (context?: { adminUser?: unknown; adminforth?: unknown }): Promise<{ allowed: boolean }> => {
    const adminUser = context?.adminUser;
    const adminforth = context?.adminforth;
    // Nothing to resolve; a session with no permissions attached holds none, so this still fails closed.
    if (!adminUser || !adminforth) return { allowed: true };
    (adminUser as { permissions?: PermissionKey[] }).permissions = await permissionsForRole(
      storeFor(adminforth),
      (adminUser as { dbUser?: { role?: unknown } }).dbUser?.role,
    );
    return { allowed: true };
  };
}

// Replaces any per-resource gate: an action declared false stays off, every other one (even AdminForth's defaults) needs a key.
export function withPermissionGates<T extends ResourceShape>(resources: readonly T[]): T[] {
  const byId = new Map(resources.map((resource) => [resourceIdOf(resource), resource]));
  return resources.map((resource) => {
    const declared = resource.options?.allowedActions ?? {};
    const id = resourceIdOf(resource);
    if (id === "") throw new Error("a resource has neither resourceId nor table, so it cannot be gated");
    const allowedActions: Record<string, unknown> = {};
    for (const action of RESOURCE_ACTIONS) {
      allowedActions[action] = declared[action] === false ? false : allowedFor(resourceKey(id, action));
    }
    return {
      ...resource,
      options: { ...(resource.options ?? {}), allowedActions },
      ...withQueryGuards(resource, id),
      ...withForeignDropdownGuard(resource, byId),
    } as T;
  });
}

// One read's bounds, above every page the console asks for (500 rows, 200 ids in one filter): past one it is refused.
export const READ_BOUNDS = { rows: 1000, values: 1000, characters: 16384 } as const;

// The read as its caller sent it, so it runs first: a fence a later hook adds is not the caller's.
export async function readBoundsGuard({ query }: { query?: unknown }) {
  const { limit, filters, search } = (query ?? {}) as { limit?: unknown; filters?: unknown; search?: unknown };
  // A number on every request (AdminForth's schema); null only on its own internal counts.
  if (typeof limit === "number" && limit > READ_BOUNDS.rows) {
    return { ok: false, error: `A read returns at most ${READ_BOUNDS.rows} rows: ask for fewer.` };
  }
  let values = 0;
  let characters = typeof search === "string" ? search.length : 0;
  // A stack, not recursion: the nesting is the caller's to choose.
  const nodes: unknown[] = [filters];
  while (nodes.length > 0 && values <= READ_BOUNDS.values && characters <= READ_BOUNDS.characters) {
    const node = nodes.pop();
    if (Array.isArray(node)) {
      for (const entry of node) nodes.push(entry);
    } else if (node && typeof node === "object") {
      const { value, subFilters } = node as { value?: unknown; subFilters?: unknown };
      nodes.push(subFilters);
      for (const item of Array.isArray(value) ? value : value === undefined ? [] : [value]) {
        values += 1;
        if (typeof item === "string") characters += item.length;
      }
    }
  }
  if (values > READ_BOUNDS.values || characters > READ_BOUNDS.characters) {
    return {
      ok: false,
      error: `A read's filters take at most ${READ_BOUNDS.values} values and ${READ_BOUNDS.characters} characters in all: narrow them.`,
    };
  }
  return { ok: true };
}

type GatedColumn = { readonly name: string; readonly backendOnly: unknown };

function gatedColumns(resource: ResourceShape | undefined): GatedColumn[] {
  const columns = (resource as { columns?: readonly Partial<GatedColumn>[] } | undefined)?.columns ?? [];
  return columns.filter(
    (column): column is GatedColumn =>
      typeof column?.name === "string" && (column.backendOnly === true || typeof column.backendOnly === "function"),
  );
}

// Filtering or sorting by a withheld column is a yes/no oracle over its value;
// AdminForth 4 refuses both on the list path itself, but not a sort on the foreign-key dropdown.
// By the key list and by each column's own gate: a column sharing another's key (an XRPL tag) is withheld with it.
function sensitiveQueryGuard(id: string, resource: ResourceShape | undefined, mode: "refuse" | "strip" = "refuse") {
  const listed = [...SENSITIVE_FIELDS, ...SERVER_ONLY_FIELDS].filter((field) => field.resourceId === id);
  const gated = gatedColumns(resource);
  if (listed.length === 0 && gated.length === 0) return null;

  return async ({ query, adminUser }: { query?: unknown; adminUser?: unknown }) => {
    const hidden = new Set(
      listed
        .filter(
          (field) =>
            SERVER_ONLY_FIELDS.includes(field) || !sessionCan(adminUser, fieldKey(field.resourceId, field.column)),
        )
        .map((field) => field.column),
    );
    for (const column of gated) {
      const gate = column.backendOnly as true | ((ctx: { adminUser: unknown }) => unknown);
      if (gate === true || Boolean(await gate({ adminUser }))) hidden.add(column.name);
    }
    if (hidden.size === 0) return { ok: true };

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

    const offending = [...hidden].filter((column) => named.has(column));
    if (offending.length === 0) return { ok: true };

    // The dropdown path strips the offending filter and sort instead of refusing: it answers in its default order.
    if (mode === "strip") {
      const prune = (node: unknown): unknown => {
        if (Array.isArray(node)) {
          return node.map(prune).filter((entry) => entry !== null);
        }
        if (!node || typeof node !== "object") return node;
        const entry = node as { field?: unknown; rightField?: unknown; subFilters?: unknown };
        const names = [entry.field, entry.rightField].filter((value): value is string => typeof value === "string");
        if (names.some((name) => offending.includes(name))) return null;
        if (entry.subFilters !== undefined) {
          return { ...entry, subFilters: prune(entry.subFilters) };
        }
        return entry;
      };
      // Prune only the offending nodes: an earlier hook's injected filter is a fence.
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

function withQueryGuards<T extends ResourceShape>(resource: T, id: string) {
  const guard = sensitiveQueryGuard(id, resource);

  // Add, never replace: a resource's own beforeDatasourceRequest (wallet_transactions' network fence) is load-bearing.
  const existing = (resource as { hooks?: Record<string, { beforeDatasourceRequest?: unknown }> }).hooks ?? {};
  const compose = (phase: "list" | "show") => ({
    ...(existing[phase] ?? {}),
    beforeDatasourceRequest: [
      readBoundsGuard,
      ...(Array.isArray(existing[phase]?.beforeDatasourceRequest)
        ? (existing[phase]?.beforeDatasourceRequest as unknown[])
        : existing[phase]?.beforeDatasourceRequest
          ? [existing[phase]?.beforeDatasourceRequest]
          : []),
      ...(guard ? [guard] : []),
    ],
  });

  return { hooks: { ...existing, list: compose("list"), show: compose("show") } };
}

// The FK dropdown filters the target's rows without running its list hooks,
// so the guard rides on the source column's dropdownList hook instead.
function withForeignDropdownGuard<T extends ResourceShape>(resource: T, byId: ReadonlyMap<string, ResourceShape>) {
  const columns = (resource as { columns?: readonly unknown[] }).columns;
  if (!Array.isArray(columns)) return {};

  let foreignKeys = false;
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

    const targets = foreign.resourceId
      ? [foreign.resourceId]
      : (foreign.polymorphicResources ?? [])
          .map((option) => option?.resourceId)
          .filter((value): value is string => typeof value === "string");

    const guards = targets
      .map((target) => sensitiveQueryGuard(target, byId.get(target), "strip"))
      .filter((value): value is NonNullable<typeof value> => value !== null);

    foreignKeys = true;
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
              readBoundsGuard,
              ...(Array.isArray(existing) ? existing : existing ? [existing] : []),
              ...guards,
            ],
          },
        },
      },
    };
  });

  return foreignKeys ? { columns: rewritten } : {};
}

export function withMenuVisibility<T extends MenuItemShape>(menu: readonly T[]): T[] {
  const keysOf = (item: MenuItemShape): readonly PermissionKey[] => {
    if (item.resourceId) return [resourceKey(item.resourceId, "list")];
    if (item.path) return DOOR_GATED_PAGES[item.path] ?? [pageKey(item.path)];
    return [];
  };

  const visibleFor = (item: MenuItemShape, adminUser: unknown): boolean => {
    const keys = keysOf(item);
    if (keys.length > 0 && !keys.some((key) => sessionCan(adminUser, key))) return false;
    if (item.children?.length) {
      return item.children.some((child) => visibleFor(child, adminUser));
    }
    return true;
  };

  return menu.map((item, index) => {
    if (item.type === "heading") {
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
      ...(item.children?.length ? { children: withMenuVisibility(item.children as readonly MenuItemShape[]) } : {}),
    } as T;
  });
}

export interface ResourceShape {
  readonly resourceId?: string;
  readonly table?: string;
  readonly label?: string;
  readonly options?: { readonly allowedActions?: Record<string, unknown> };
}

// Mirrors AdminForth's resourceId ?? table default: the gates are installed before AdminForth applies it.
export function resourceIdOf(resource: ResourceShape): string {
  return resource.resourceId ?? resource.table ?? "";
}

export interface CatalogSubject {
  readonly id: string;
  readonly label: string;
  readonly description?: string;
  readonly cells: Readonly<Record<string, { key: PermissionKey; risk: PermissionRisk } | null>>;
}

export interface CatalogSection {
  readonly title: string;
  readonly actions: readonly { readonly id: string; readonly label: string }[];
  readonly subjects: readonly CatalogSubject[];
}

const ACCESS_COLUMN = [{ id: "access", label: "Allowed" }] as const;

const RESOURCE_COLUMNS = RESOURCE_ACTIONS.map((action) => ({
  id: action,
  label: action[0].toUpperCase() + action.slice(1),
}));

export function gateableActions(resource: ResourceShape): ResourceAction[] {
  const declared = resource.options?.allowedActions ?? {};
  return RESOURCE_ACTIONS.filter((action) => declared[action] !== false);
}

function resourceRisk(action: ResourceAction): PermissionRisk {
  return MUTATING_ACTIONS.includes(action) ? "high" : "normal";
}

export interface CatalogInput {
  readonly resources: readonly ResourceShape[];
  /** resourceId or page path -> the sidebar heading it sits under. */
  readonly groups: ReadonlyMap<string, string>;
  readonly pages: readonly { readonly path: string; readonly label: string }[];
}

// A resource missing from the menu lands in "Other"; dropping it would leave it ungrantable.
export function catalogOf(input: CatalogInput): CatalogSection[] {
  const byGroup = new Map<string, CatalogSubject[]>();

  for (const resource of input.resources) {
    const id = resourceIdOf(resource);
    const actions = gateableActions(resource);
    if (id === "" || actions.length === 0) continue;
    const cells: Record<string, { key: PermissionKey; risk: PermissionRisk } | null> = {};
    for (const action of RESOURCE_ACTIONS) {
      cells[action] = actions.includes(action) ? { key: resourceKey(id, action), risk: resourceRisk(action) } : null;
    }
    const group = input.groups.get(id) ?? "Other";
    const subjects = byGroup.get(group) ?? [];
    subjects.push({ id, label: resource.label ?? id, cells });
    byGroup.set(group, subjects);
  }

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
    title: "Actions",
    actions: ACCESS_COLUMN,
    subjects: DOORS.map((door) => ({
      id: door.door,
      label: door.label,
      description: door.description,
      cells: { access: { key: doorKey(door.door), risk: door.risk } },
    })),
  });

  const resourceLabel = (id: string) => input.resources.find((resource) => resourceIdOf(resource) === id)?.label ?? id;
  sections.push({
    title: "Sensitive fields",
    actions: ACCESS_COLUMN,
    subjects: SENSITIVE_FIELDS.map((field) => ({
      id: `${field.resourceId}.${field.column}`,
      label: `${field.label} — ${resourceLabel(field.resourceId)}`,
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
  readonly customization?: {
    readonly customPages?: readonly {
      readonly path?: string;
      readonly component?: { readonly meta?: Readonly<Record<string, unknown>> };
    }[];
  };
  /** resourceId -> section title, for resources the menu does not place. */
  readonly sections?: Readonly<Record<string, string>>;
}

function sectionTitle(heading: string): string {
  return heading.charAt(0).toUpperCase() + heading.slice(1).toLowerCase();
}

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
  for (const [id, title] of Object.entries(config.sections ?? {})) {
    if (!groups.has(id)) groups.set(id, title);
  }

  const pages = (config.customization?.customPages ?? [])
    // Pages without the console chrome are sign-in steps; no menu entry reaches them.
    .filter((page) => page.component?.meta?.sidebarAndHeader !== "none")
    .map((page) => page.path)
    .filter(
      (path): path is string => typeof path === "string" && path.length > 0 && !Object.hasOwn(DOOR_GATED_PAGES, path),
    )
    // A custom page that renders an existing resource is governed by that resource's grants.
    .filter(
      (path) =>
        !config.resources?.some((resource) => {
          const resourcePath = `/resource/${resource.resourceId ?? resource.table}`;
          return path === resourcePath || path.startsWith(`${resourcePath}/`);
        }),
    )
    .map((path) => ({ path, label: pageLabels.get(path) ?? path }));

  return { resources: config.resources ?? [], groups, pages };
}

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
