// The editor reads its own emission back through `record`, so a careless emit loops forever and freezes the tab.
// Rule: an emission equal to the last is not sent, and an incoming value equal to the last emission is not adopted.
import { WILDCARD, can } from "../shared/can.js";

export { WILDCARD };

export function keysFrom(value: unknown): string[] {
  let list: unknown = value;
  if (typeof list === "string") {
    try {
      list = JSON.parse(list);
    } catch {
      list = null;
    }
  }
  if (!Array.isArray(list)) return [];
  return list.filter((key): key is string => typeof key === "string" && key.length > 0);
}

export function signatureOf(keys: Iterable<string>): string {
  return [...keys].sort().join("\n");
}

// Unknown keys are dropped: the backend would refuse them on save.
export function selectionFrom(keys: readonly string[], allKeys: readonly string[]): Set<string> {
  if (keys.includes(WILDCARD)) return new Set(allKeys);
  const known = new Set(allKeys);
  return new Set(keys.filter((key) => known.has(key)));
}

export function emissionFor(selected: Iterable<string>, echo: string | null): { keys: string[]; echo: string } | null {
  const keys = [...selected].sort();
  const signature = keys.join("\n");
  if (signature === echo) return null;
  return { keys, echo: signature };
}

// Null for our own echo; only a real adoption may trigger the wildcard rewrite.
export function adoptionOf(
  value: unknown,
  echo: string | null,
  allKeys: readonly string[],
): { wildcard: boolean; strays: string[]; selected: Set<string> } | null {
  const keys = keysFrom(value);
  if (signatureOf(keys) === echo) return null;
  const wildcard = keys.includes(WILDCARD);
  const known = new Set(allKeys);
  return {
    wildcard,
    strays: wildcard ? [] : [...new Set(keys.filter((key) => !known.has(key)))],
    selected: selectionFrom(keys, allKeys),
  };
}

// The Roles page: the catalog's keys as plain rows in three menu sections. Rendering only: validateGrants
// and the admin_roles hooks refuse on their own.

export type Risk = "normal" | "high";
export interface CatalogSection {
  title: string;
  actions: { id: string; label: string }[];
  subjects: {
    id: string;
    label: string;
    description?: string;
    cells: Record<string, { key: string; risk: Risk } | null>;
  }[];
}

type Sub = readonly [label: string, key: string];
type RowSpec = { label: string; subs: readonly Sub[]; desc?: string };
const view = (resource: string): Sub[] => [
  ["List", `${resource}:list`],
  ["Open", `${resource}:show`],
  ["Filter", `${resource}:filter`],
];
const edits = (resource: string, create: string): Sub[] => [
  [create, `${resource}:create`],
  ["Edit", `${resource}:edit`],
  ["Delete", `${resource}:delete`],
];
const one = (label: string, key: string, desc: string): RowSpec => ({ label, subs: [["", key]], desc });
const many = (label: string, subs: readonly Sub[]): RowSpec => ({ label, subs });

// Every key the catalog holds sits in exactly one row (rolePermissions.test.ts checks it against the live catalog).
const LAYOUT: readonly { id: string; label: string; rows: readonly RowSpec[] }[] = [
  {
    id: "merchant",
    label: "Merchant",
    rows: [
      one("Home", "page:/overview", "Opens the Home page"),
      one("Balances", "custom:balances.read", "Held, ready to pay out, arriving"),
      one("Receive into the treasury", "custom:treasury.receive", "Shows the treasury address and QR"),
      many("Payments", view("payments")),
      many("Payment addresses", [
        ["Sender", "field:payments.sender_address"],
        ["Deposit address", "field:payments.deposit_address"],
      ]),
      many("Payouts", view("withdrawals")),
      one("Send a payout", "custom:withdrawals.create", "Moves money out of the treasury"),
      one("Fail a payout", "custom:withdrawals.fail", "Ends a payout that cannot be paid"),
      one("Approve a payout", "custom:withdrawals.approve", "Sends or rejects a payout held for approval"),
      one("Send a held payout", "custom:payouts.release_repeated", "Sends a payout an outside transfer seemed to pay"),
      one("Hold payout sends", "custom:payouts.hold", "Stops every send until released"),
      many("Payout destinations", [
        ["Address", "field:withdrawals.destination_address"],
        ["Tag", "field:withdrawals.destination_tag"],
      ]),
      many("Customers", view("deposit_wallets")),
      one("Deposit addresses", "field:deposit_wallets.address", "Shows each customer’s deposit address"),
    ],
  },
  {
    id: "chain",
    label: "Blockchain",
    rows: [
      many("Networks", view("blockchains")),
      one(
        "Add networks and tokens",
        "custom:blockchains.configure",
        "Adds a network, lists a token, switches its deposits and payouts",
      ),
      one("Clear a scanner halt", "custom:scanners.clear_halt", "Lets a halted scanner read on"),
      many("Confirmations", view("confirmation_policy_heads")),
      one("Set confirmations", "custom:confirmation_policy.configure", "Decides when a deposit is final"),
      one("Set fee limits", "custom:fee_policy.configure", "Caps what a payout may spend in fees"),
      one("Count treasury money", "custom:treasury.count", "Makes money found on chain payable"),
      one(
        "Start a network over",
        "custom:treasury.rebind",
        "Removes a halted network’s data and binds it to this seed",
      ),
      one("Acknowledge incidents", "custom:treasury_incidents.acknowledge", "Closes a treasury alert"),
      one("Run a sweep", "custom:sweeps.run", "Moves customer deposits to the treasury"),
      one("Set the sweep interval", "custom:sweeps.interval", "Paces Auto sweep on a network"),
      one("Retry set-aside items", "custom:lane_items.return", "Returns a stuck item to its queue"),
      many("Transactions", view("wallet_transactions")),
      many("Transaction addresses", [
        ["Sender", "field:wallet_transactions.sender_address"],
        ["Recipient", "field:wallet_transactions.recipient_address"],
      ]),
      many("On-chain records", view("chain_transactions")),
      many("Record addresses", [
        ["Sender", "field:chain_transactions.sender_address"],
        ["Recipient", "field:chain_transactions.recipient_address"],
      ]),
      one(
        "Decide unrequested arrivals",
        "custom:unrequested_arrivals.decide",
        "Accepts or dismisses coins nobody requested",
      ),
      many("Assets", view("coins")),
      one("Add an asset", "coins:create", "Creates a new asset"),
      one("Edit price sources", "custom:coins.price_sources", "Changes which market prices an asset"),
      many("Chain families", view("chains")),
      many("Wallets", view("wallets")),
      one("Wallet addresses", "field:wallets.address", "Shows every address the system derived"),
      many("Chain sync", view("chain_sync_checkpoints")),
      many("Reconciliation", view("outbound_reconciliation_cases")),
      one(
        "Fail a replaced payout",
        "custom:withdrawals.fail_consumed_nonce",
        "Ends a payout another transaction replaced",
      ),
      one("Resolve a case", "custom:cases.resolve", "Closes a payout's case once the chain is checked"),
      many("Reorgs", view("outbound_canonical_reorg_cases")),
      many("Deposit gaps", view("deposit_gaps")),
      one("Credit a deposit gap", "custom:deposit_gaps.credit", "Credits money found at a customer address"),
    ],
  },
  {
    id: "system",
    label: "System",
    rows: [
      many("Audit log", view("audit_events")),
      many("Audit changes", [
        ["Before", "field:audit_events.before_state"],
        ["After", "field:audit_events.after_state"],
        ["Metadata", "field:audit_events.metadata"],
      ]),
      one("Prices", "page:/rates", "Opens the Prices page"),
      one("Reference data", "custom:reference.read", "Networks, coins and rates every page reads"),
      one("Switch price sources", "custom:rate_sources.configure", "Turns a price provider on or off"),
      one("Set payout approval", "custom:payout_limits.configure", "Decides which payouts wait for a person"),
      one("Webhooks", "custom:webhooks.read", "Opens the Webhooks and Deliveries pages"),
      one("Manage webhooks", "custom:webhooks.manage", "Adds endpoints, rotates secrets, sends again"),
      one(
        "Private webhook addresses",
        "custom:webhooks.private_addresses",
        "Lets webhooks reach this server’s own network",
      ),
      many("Users", [...view("admin_users"), ...edits("admin_users", "Invite")]),
      one("Reset 2FA", "custom:twofa.reset", "Clears an authenticator and signs out"),
      one("End sessions", "custom:sessions.manage", "Signs another user out"),
      many("Roles", [...view("admin_roles"), ...edits("admin_roles", "Create")]),
      one("Assistant", "custom:assistant.use", "Sends questions to the AI provider"),
      many("Assistant chats", [
        ["List", "agent_sessions:list"],
        ["Open", "agent_sessions:show"],
      ]),
      many("Assistant transcripts", [
        ["List", "agent_turns:list"],
        ["Open", "agent_turns:show"],
      ]),
      one("AI client full access", "custom:mcp.full", "Lets an AI client change what you can, not only read"),
    ],
  },
];

export interface MatrixRow {
  id: string;
  label: string;
  desc: string;
  risk: boolean;
  keys: string[];
  subs: { label: string; key: string; risk: boolean }[];
}
export interface MatrixSection {
  id: string;
  label: string;
  rows: MatrixRow[];
  keys: string[];
}

export function catalogRisks(catalog: readonly CatalogSection[]): Map<string, Risk> {
  const risks = new Map<string, Risk>();
  for (const section of catalog) {
    for (const subject of section.subjects ?? []) {
      for (const cell of Object.values(subject.cells ?? {})) if (cell) risks.set(cell.key, cell.risk);
    }
  }
  return risks;
}

// A layout key the catalog lacks (another mode, a retired resource) gets no switch; risk is the catalog's.
export function matrixOf(catalog: readonly CatalogSection[]): MatrixSection[] {
  const risks = catalogRisks(catalog);
  return LAYOUT.map((section) => {
    const rows = section.rows.flatMap((spec, index): MatrixRow[] => {
      const subs = spec.subs
        .filter(([, key]) => risks.has(key))
        .map(([label, key]) => ({ label, key, risk: risks.get(key) === "high" }));
      if (subs.length === 0) return [];
      return [
        {
          id: `${section.id}-${index}`,
          label: spec.label,
          desc: spec.desc ?? "",
          risk: subs.some((sub) => sub.risk),
          keys: subs.map((sub) => sub.key),
          subs,
        },
      ];
    });
    return { id: section.id, label: section.label, rows, keys: rows.flatMap((row) => row.keys) };
  });
}

export type Switch = "on" | "off" | "mixed";
export function switchOf(held: ReadonlySet<string>, keys: readonly string[]): Switch {
  const n = keys.filter((key) => held.has(key)).length;
  return n === 0 ? "off" : n === keys.length ? "on" : "mixed";
}

export function flipped(held: ReadonlySet<string>, keys: readonly string[], on: boolean): Set<string> {
  const next = new Set(held);
  for (const key of keys) {
    if (on) next.add(key);
    else next.delete(key);
  }
  return next;
}

export type RoleRow = { name: string; label?: unknown; permissions?: unknown; created_at?: unknown };
export interface RoleColumn {
  name: string;
  title: string;
  note: string;
  wildcard: boolean;
  /** Stored keys no catalog key matches: they grant nothing, and a save drops them. */
  strays: string[];
  /** The stored grants within the catalog, the wildcard expanded. */
  base: Set<string>;
  counts(held: ReadonlySet<string>): { count: string; total: string; risky: string };
}

const titled = (name: string) => (name ? name[0].toUpperCase() + name.slice(1).replaceAll("_", " ") : "");

export function roleColumn(row: RoleRow, catalog: readonly string[], risky: ReadonlySet<string>): RoleColumn {
  const keys = keysFrom(row.permissions);
  const wildcard = keys.includes(WILDCARD);
  const known = new Set(catalog);
  const label = typeof row.label === "string" ? row.label : "";
  // Seeded labels read "Operator — treasury and network operations": the note is what follows the title.
  const note = label.includes(" — ") ? label.slice(label.indexOf(" — ") + 3) : label;
  return {
    name: row.name,
    title: titled(row.name),
    note: note ? note[0].toUpperCase() + note.slice(1) : "",
    wildcard,
    strays: [...new Set(keys.filter((key) => key !== WILDCARD && !known.has(key)))].sort(),
    base: selectionFrom(keys, catalog),
    counts: (held) => ({
      count: wildcard ? "All" : String(held.size),
      total: wildcard ? "" : `of ${catalog.length}`,
      risky: `${[...held].filter((key) => risky.has(key)).length} of ${risky.size}`,
    }),
  };
}

// Seeded roles first, from the most access to the least, then the roles people added, oldest first.
const SEEDED = ["security_admin", "operator", "merchant", "approver", "observer"];
export function roleOrder<T extends RoleRow>(rows: readonly T[]): T[] {
  const rank = (row: T) => (SEEDED.includes(row.name) ? SEEDED.indexOf(row.name) : SEEDED.length);
  return [...rows].sort(
    (a, b) =>
      rank(a) - rank(b) ||
      String(a.created_at ?? "").localeCompare(String(b.created_at ?? "")) ||
      a.name.localeCompare(b.name),
  );
}

export function changesOf(base: ReadonlySet<string>, held: ReadonlySet<string>): string[] {
  return [...new Set([...base, ...held])].filter((key) => base.has(key) !== held.has(key));
}

// This page's changes applied to the role's latest stored grants, so a save never undoes someone else's.
export function savedGrants(
  stored: unknown,
  base: ReadonlySet<string>,
  held: ReadonlySet<string>,
  catalog: readonly string[],
): string[] {
  const next = selectionFrom(keysFrom(stored), catalog);
  for (const key of held) if (!base.has(key)) next.add(key);
  for (const key of base) if (!held.has(key)) next.delete(key);
  return [...next].sort();
}

// One save per role, one after another: a refusal names its role and the others still save.
export async function saveEach(names: readonly string[], save: (name: string) => Promise<string>) {
  const saved: string[] = [];
  const failed: { name: string; error: string }[] = [];
  for (const name of names) {
    let error: string;
    try {
      error = await save(name);
    } catch {
      error = "Not saved. Try again.";
    }
    if (error) failed.push({ name, error });
    else saved.push(name);
  }
  return { saved, failed };
}

export type RoleAct = { id: "grant" | "revoke" | "edit" | "duplicate" | "delete"; label: string; note: string };

/** A role column's menu: each action for the key that runs it, muted with its reason when it cannot run. */
export function roleActs(
  viewer: unknown,
  role: { wildcard: boolean; holders: number | null },
  section: string,
): RoleAct[] {
  const acts: RoleAct[] = [];
  if (can(viewer, "admin_roles:edit")) {
    // The full-access role stays as it is: a saved list would leave out every key added later.
    const fixed = role.wildcard ? "Full access" : "";
    acts.push(
      { id: "grant", label: `Grant all in ${section}`, note: fixed },
      { id: "revoke", label: `Revoke all in ${section}`, note: fixed },
      { id: "edit", label: "Edit", note: "" },
    );
  }
  if (can(viewer, "admin_roles:create")) acts.push({ id: "duplicate", label: "Duplicate", note: "" });
  if (can(viewer, "admin_roles:delete")) {
    const held = role.holders ?? 0;
    acts.push({ id: "delete", label: "Delete", note: held > 0 ? `${held} user${held === 1 ? "" : "s"}` : "" });
  }
  return acts;
}

// The database's own check (ck_admin_roles_name), answered before the round trip.
export function nameRefusal(name: string, taken: readonly string[]): string {
  if (!/^[a-z][a-z0-9_]{1,63}$/.test(name)) return "Use lowercase letters, digits and underscores";
  return taken.includes(name) ? "Name already in use" : "";
}

// As the seeded roles' labels read, so the Users page shows the title before the dash.
export function labelFor(name: string, description: string): string {
  const text = description.trim();
  return text ? `${titled(name)} — ${text}` : titled(name);
}
