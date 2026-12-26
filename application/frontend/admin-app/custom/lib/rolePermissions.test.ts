import test from "node:test";
import assert from "node:assert/strict";

import {
  WILDCARD,
  adoptionOf,
  changesOf,
  emissionFor,
  keysFrom,
  labelFor,
  matrixOf,
  nameRefusal,
  roleActs,
  roleColumn,
  roleOrder,
  savedGrants,
  saveEach,
  selectionFrom,
  signatureOf,
  switchOf,
  type CatalogSection,
} from "./rolePermissions.js";

const CATALOG = ["chains:list", "chains:show", "wallets:list", "field:wallets.address"];

test("a stored value becomes keys in any spelling the connector returns", () => {
  assert.deepEqual(keysFrom(["a", "b"]), ["a", "b"]);
  assert.deepEqual(keysFrom('["a","b"]'), ["a", "b"]);
  assert.deepEqual(keysFrom(["a", 1, "", null, "b"]), ["a", "b"]);
  for (const nothing of [undefined, null, "", "not json", {}, 7, '{"a":1}']) {
    assert.deepEqual(keysFrom(nothing), [], JSON.stringify(nothing));
  }
});

test("the wildcard ticks the whole catalog and an unknown key ticks nothing", () => {
  assert.deepEqual([...selectionFrom([WILDCARD], CATALOG)].sort(), [...CATALOG].sort());
  assert.deepEqual([...selectionFrom(["chains:list"], CATALOG)], ["chains:list"]);
  assert.deepEqual([...selectionFrom(["chains:list", "treasury:drain"], CATALOG)], ["chains:list"]);
  assert.deepEqual([...selectionFrom([], CATALOG)], []);
});

test("an emission fed back as an incoming value stops the cycle", () => {
  let echo: string | null = null;

  const first = adoptionOf([WILDCARD], echo, CATALOG);
  assert.ok(first, "the stored wildcard was not adopted");
  assert.equal(first.wildcard, true);
  assert.equal(first.selected.size, CATALOG.length);

  const emission = emissionFor(first.selected, echo);
  assert.ok(emission, "the wildcard expansion was not emitted");
  assert.deepEqual(emission.keys, [...CATALOG].sort());
  echo = emission.echo;

  // Our own echo comes back: neither half may act on it, so both answers are asserted.
  assert.equal(adoptionOf(emission.keys, echo, CATALOG), null, "our own echo was adopted");
  assert.equal(emissionFor(first.selected, echo), null, "an unchanged selection was re-emitted");

  // And the same value in the other spelling is still recognised as the echo.
  assert.equal(adoptionOf(JSON.stringify(emission.keys), echo, CATALOG), null);
});

test("a real change still gets through, in both directions", () => {
  let echo: string | null = signatureOf(["chains:list"]);

  const emission = emissionFor(new Set<string>(), echo);
  assert.ok(emission, "clearing the last permission was swallowed");
  assert.deepEqual(emission.keys, []);
  echo = emission.echo;
  assert.equal(emissionFor(new Set<string>(), echo), null);

  const adoption = adoptionOf(["wallets:list"], echo, CATALOG);
  assert.ok(adoption, "an outside change was mistaken for an echo");
  assert.deepEqual([...adoption.selected], ["wallets:list"]);
  assert.equal(adoption.wildcard, false);
  assert.deepEqual(adoption.strays, []);
});

test("the record loading late is an adoption, not an echo", () => {
  const echo: string | null = null;
  const empty = adoptionOf(undefined, echo, CATALOG);
  assert.ok(empty);
  assert.equal(empty.selected.size, 0);

  assert.equal(emissionFor(empty.selected, echo)?.keys.length, 0);
  const late = adoptionOf(["chains:list", "chains:show"], echo, CATALOG);
  assert.ok(late, "the late-arriving record was ignored");
  assert.equal(late.selected.size, 2);
});

test("keys the catalog lost are named rather than silently carried", () => {
  const adoption = adoptionOf(["chains:list", "gone:list", "also_gone:show"], null, CATALOG);
  assert.ok(adoption);
  assert.deepEqual(adoption.strays.sort(), ["also_gone:show", "gone:list"]);
  assert.deepEqual([...adoption.selected], ["chains:list"]);
  assert.deepEqual(adoptionOf([WILDCARD], null, CATALOG)?.strays, []);
});

test("the signature is order-independent, so a reordered array is the same value", () => {
  assert.equal(signatureOf(["b", "a"]), signatureOf(["a", "b"]));
  const echo = signatureOf(["a", "b"]);
  assert.equal(adoptionOf(["b", "a"], echo, ["a", "b"]), null);
});

// The Roles page's matrix over the live catalog.
async function liveCatalog(): Promise<CatalogSection[]> {
  const { CONSOLE_CATALOG_INPUT } = await import("../../src/index.js");
  const { catalogOf } = await import("../../src/permissions.js");
  return catalogOf(CONSOLE_CATALOG_INPUT) as CatalogSection[];
}
const keysIn = (catalog: CatalogSection[]) =>
  catalog.flatMap((section) =>
    section.subjects.flatMap((subject) => Object.values(subject.cells).flatMap((cell) => (cell ? [cell.key] : []))),
  );
const rowNamed = (matrix: ReturnType<typeof matrixOf>, label: string) =>
  matrix.flatMap((section) => section.rows).find((row) => row.label === label)!;

test("the Roles matrix places every key the console checks exactly once, in the three menu sections", async () => {
  const catalog = await liveCatalog();
  const matrix = matrixOf(catalog);
  assert.deepEqual(
    matrix.map((section) => section.label),
    ["Merchant", "Blockchain", "System"],
  );
  const placed = matrix.flatMap((section) => section.rows.flatMap((row) => row.keys));
  assert.equal(new Set(placed).size, placed.length, "a key has two switches");
  assert.deepEqual(
    [...placed].sort(),
    [...new Set(keysIn(catalog))].sort(),
    "a key the console checks has no switch, or a switch grants nothing",
  );
  for (const section of matrix)
    assert.deepEqual(
      section.keys,
      section.rows.flatMap((row) => row.keys),
    );
});

test("rows read in plain words, a resource's actions as its sub-rows", async () => {
  const matrix = matrixOf(await liveCatalog());
  assert.deepEqual(
    matrix[0].rows.map((row) => row.label),
    [
      "Home",
      "Balances",
      "Receive into the treasury",
      "Payments",
      "Payment addresses",
      "Payouts",
      "Send a payout",
      "End a stuck payout",
      "Approve a payout",
      "Send a held payout",
      "Hold payout sends",
      "Payout destinations",
      "Customers",
      "Deposit addresses",
    ],
  );
  assert.deepEqual(
    rowNamed(matrix, "Payments").subs.map((sub) => [sub.label, sub.key]),
    [
      ["List", "payments:list"],
      ["Open", "payments:show"],
      ["Filter", "payments:filter"],
    ],
  );
  assert.deepEqual(rowNamed(matrix, "Home").keys, ["page:/overview"]);
  assert.equal(rowNamed(matrix, "Home").desc, "Opens the Home page");
  assert.deepEqual(
    rowNamed(matrix, "Users").subs.map((sub) => sub.label),
    ["List", "Open", "Filter", "Invite", "Edit", "Delete"],
  );
});

test("a row is high risk when the catalog marks any of its keys high", async () => {
  const matrix = matrixOf(await liveCatalog());
  assert.equal(rowNamed(matrix, "Receive into the treasury").risk, true);
  assert.equal(rowNamed(matrix, "Send a payout").risk, true);
  assert.equal(rowNamed(matrix, "Payment addresses").risk, true);
  assert.equal(rowNamed(matrix, "Payments").risk, false);
  assert.equal(rowNamed(matrix, "Home").risk, false);
  const users = rowNamed(matrix, "Users");
  assert.equal(users.risk, true);
  assert.deepEqual(
    users.subs.map((sub) => sub.risk),
    [false, false, false, true, true, true],
  );
});

test("a key the catalog lacks gets no switch, a row left with none is dropped, and risk is the catalog's", () => {
  const tiny: CatalogSection[] = [
    {
      title: "Merchant",
      actions: [],
      subjects: [
        {
          id: "payments",
          label: "Payments",
          cells: {
            list: { key: "payments:list", risk: "normal" },
            show: { key: "payments:show", risk: "normal" },
            filter: null,
          },
        },
      ],
    },
    {
      title: "Actions",
      actions: [],
      subjects: [
        {
          id: "withdrawals.create",
          label: "Queue a payout",
          cells: { access: { key: "custom:withdrawals.create", risk: "normal" } },
        },
      ],
    },
  ];
  const matrix = matrixOf(tiny);
  assert.deepEqual(
    matrix.map((section) => section.rows.map((row) => row.label)),
    [["Payments", "Send a payout"], [], []],
  );
  assert.deepEqual(rowNamed(matrix, "Payments").keys, ["payments:list", "payments:show"]);
  assert.equal(rowNamed(matrix, "Send a payout").risk, false);
});

test("a switch is on when the role holds every key under it, mixed when some, off when none", () => {
  const held = new Set(["a", "b"]);
  assert.equal(switchOf(held, ["a", "b"]), "on");
  assert.equal(switchOf(held, ["a"]), "on");
  assert.equal(switchOf(held, ["a", "c"]), "mixed");
  assert.equal(switchOf(held, ["c", "d"]), "off");
});

test("a role reads All with the wildcard, else n of the catalog; keys nothing checks are named and never counted", () => {
  const catalog = ["a:list", "a:show", "b:edit"];
  const risky = new Set(["b:edit"]);
  const operator = roleColumn(
    {
      name: "operator",
      label: "Operator — treasury and network operations",
      permissions: ["a:list", "b:edit", "tokens:list", "tokens:show"],
    },
    catalog,
    risky,
  );
  assert.deepEqual(
    [operator.title, operator.note, operator.wildcard],
    ["Operator", "Treasury and network operations", false],
  );
  assert.deepEqual([...operator.base].sort(), ["a:list", "b:edit"]);
  assert.deepEqual(operator.strays, ["tokens:list", "tokens:show"]);
  assert.deepEqual(operator.counts(operator.base), { count: "2", total: "of 3", risky: "1 of 1" });
  assert.deepEqual(operator.counts(new Set(["a:show"])), { count: "1", total: "of 3", risky: "0 of 1" });

  const admin = roleColumn(
    { name: "security_admin", label: "Security Admin — full access", permissions: '["*"]' },
    catalog,
    risky,
  );
  assert.deepEqual(
    [admin.title, admin.note, admin.wildcard, admin.base.size, admin.strays.length],
    ["Security admin", "Full access", true, 3, 0],
  );
  assert.deepEqual(admin.counts(admin.base), { count: "All", total: "", risky: "1 of 1" });

  const custom = roleColumn({ name: "support_lead", label: "Answers customers", permissions: null }, catalog, risky);
  assert.deepEqual([custom.title, custom.note, custom.base.size], ["Support lead", "Answers customers", 0]);
});

test("changes are every key a role gains or loses on the page", () => {
  assert.deepEqual(changesOf(new Set(["a", "b"]), new Set(["b", "c"])).sort(), ["a", "c"]);
  assert.deepEqual(changesOf(new Set(["a"]), new Set(["a"])), []);
});

test("a save applies this page's changes to the role's latest stored grants", () => {
  const catalog = ["a", "b", "c", "d"];
  // a revoked and c granted here; meanwhile someone else granted d, and a retired key is still stored.
  assert.deepEqual(savedGrants(["a", "b", "d", "tokens:list"], new Set(["a", "b"]), new Set(["b", "c"]), catalog), [
    "b",
    "c",
    "d",
  ]);
  assert.deepEqual(savedGrants('["a"]', new Set(["a"]), new Set(), catalog), []);
  assert.deepEqual(savedGrants(["*"], new Set(catalog), new Set(["a", "b", "c"]), catalog), ["a", "b", "c"]);
});

test("each changed role is saved on its own, in order; one that fails is named and the others stay saved", async () => {
  const calls: string[] = [];
  const refusal = "A role cannot be given permissions your own role does not hold: custom:withdrawals.end.";
  const outcome = await saveEach(["operator", "merchant", "observer"], async (name) => {
    calls.push(name);
    if (name === "merchant") return refusal;
    if (name === "observer") throw new Error("socket hang up");
    return "";
  });
  assert.deepEqual(calls, ["operator", "merchant", "observer"]);
  assert.deepEqual(outcome, {
    saved: ["operator"],
    failed: [
      { name: "merchant", error: refusal },
      { name: "observer", error: "Not saved. Try again." },
    ],
  });
});

test("a role's menu offers each action only for the key that runs it, and says why one cannot run", () => {
  const all = { permissions: [WILDCARD] };
  const plain = { wildcard: false, holders: 0 };
  assert.deepEqual(roleActs(all, plain, "Merchant"), [
    { id: "grant", label: "Grant all in Merchant", note: "" },
    { id: "revoke", label: "Revoke all in Merchant", note: "" },
    { id: "edit", label: "Edit", note: "" },
    { id: "duplicate", label: "Duplicate", note: "" },
    { id: "delete", label: "Delete", note: "" },
  ]);
  // Full access stays as it is; a role somebody holds is not deleted.
  assert.deepEqual(
    roleActs(all, { wildcard: true, holders: 1 }, "System")
      .filter((act) => act.note)
      .map((act) => [act.id, act.note]),
    [
      ["grant", "Full access"],
      ["revoke", "Full access"],
      ["delete", "1 user"],
    ],
  );
  assert.equal(
    roleActs(all, { wildcard: false, holders: 2 }, "System").find((act) => act.id === "delete")?.note,
    "2 users",
  );
  // Holders unknown without admin_users:list: Delete is offered and the delete hook refuses a role in use.
  assert.equal(
    roleActs(all, { wildcard: false, holders: null }, "System").find((act) => act.id === "delete")?.note,
    "",
  );
  for (const [key, ids] of [
    ["admin_roles:edit", ["grant", "revoke", "edit"]],
    ["admin_roles:create", ["duplicate"]],
    ["admin_roles:delete", ["delete"]],
  ] as const) {
    assert.deepEqual(
      roleActs({ permissions: [key] }, plain, "Merchant").map((act) => act.id),
      ids,
      key,
    );
  }
  assert.deepEqual(
    roleActs({ permissions: ["admin_roles:list", "admin_roles:show", "admin_roles:filter"] }, plain, "Merchant"),
    [],
  );
});

test("a new role's name is one lower-case identifier nobody uses, as the database checks it", () => {
  assert.equal(nameRefusal("support_lead", ["operator"]), "");
  assert.equal(nameRefusal("a".repeat(64), []), "");
  for (const bad of ["", "s", "Support", "1st", "support-lead", "support lead", "a".repeat(65)]) {
    assert.equal(nameRefusal(bad, []), "Use lowercase letters, digits and underscores", JSON.stringify(bad));
  }
  assert.equal(nameRefusal("operator", ["operator"]), "Name already in use");
});

test("columns read from the most access to the least, then the roles people added, oldest first", () => {
  const rows = [
    { name: "merchant", created_at: "2026-01-01T00:00:01Z" },
    { name: "zeta", created_at: "2026-02-01T00:00:00Z" },
    { name: "observer", created_at: "2026-01-01T00:00:02Z" },
    { name: "alpha", created_at: "2026-03-01T00:00:00Z" },
    { name: "approver", created_at: "2026-04-01T00:00:00Z" },
    { name: "operator", created_at: "2026-01-01T00:00:03Z" },
    { name: "security_admin", created_at: "2026-01-01T00:00:00Z" },
  ];
  assert.deepEqual(
    roleOrder(rows).map((row) => row.name),
    ["security_admin", "operator", "merchant", "approver", "observer", "zeta", "alpha"],
  );
});

test("a new role's description follows the seeded roles' label: its title, then what it is for", () => {
  assert.equal(labelFor("support_lead", "Answers customers"), "Support lead — Answers customers");
  assert.equal(labelFor("support_lead", "  "), "Support lead");
});
