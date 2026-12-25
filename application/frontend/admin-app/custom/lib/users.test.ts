import assert from "node:assert/strict";
import test from "node:test";
import {
  grantsText,
  inviteRefusal,
  lastAdministrator,
  outranks,
  roleTitle,
  sessionsText,
  shownAccounts,
  userActs,
} from "./users.js";

const roles = [
  { name: "security_admin", label: "Security Admin — full access", permissions: ["*"] },
  {
    name: "operator",
    label: "Operator — treasury and network operations",
    permissions: ["audit_events:list", "custom:sweeps.run"],
  },
  { name: "auditor", label: "Auditor", permissions: '["audit_events:list"]' },
];
const roleOf = (name: string) => roles.find((role) => role.name === name);
const accounts = [
  { id: "1", email: "olena@example.com", role: "security_admin" },
  { id: "2", email: "daniel@example.com", role: { pk: "operator", label: "Operator" } },
  { id: "3", email: "lucas@example.com", role: "auditor" },
];

test("a role reads by the short name before its description, and by its key when it has no row", () => {
  assert.equal(roleTitle(roleOf("security_admin"), "security_admin"), "Security Admin");
  assert.equal(roleTitle(roleOf("auditor"), "auditor"), "Auditor");
  assert.equal(roleTitle(undefined, "security_admin"), "Security admin");
  assert.equal(roleTitle(undefined, ""), "");
});

test("search matches the email anywhere; Email and Role sort both ways, email breaking ties", () => {
  const title = (name: string) => roleTitle(roleOf(name), name);
  assert.deepEqual(
    shownAccounts(accounts, { q: " LUCAS ", sort: "email", up: true }, title).map((a) => a.id),
    ["3"],
  );
  assert.deepEqual(
    shownAccounts(accounts, { q: "", sort: "email", up: true }, title).map((a) => a.id),
    ["2", "3", "1"],
  );
  assert.deepEqual(
    shownAccounts(accounts, { q: "", sort: "email", up: false }, title).map((a) => a.id),
    ["1", "3", "2"],
  );
  assert.deepEqual(
    shownAccounts(accounts, { q: "", sort: "role", up: true }, title).map((a) => a.id),
    ["3", "2", "1"],
  );
});

test("the last account that can edit roles is the last administrator; a second one frees both", () => {
  const roleNamed = (account: { role: unknown }) =>
    roleOf(typeof account.role === "string" ? account.role : String((account.role as { pk: string }).pk));
  assert.equal(lastAdministrator(accounts[0], accounts, roleNamed), true);
  assert.equal(lastAdministrator(accounts[1], accounts, roleNamed), false);
  const two = [...accounts, { id: "4", email: "mei@example.com", role: "security_admin" }];
  assert.equal(lastAdministrator(two[0], two, roleNamed), false);
});

test("a role outranks a viewer holding fewer keys; the wildcard outranks nobody and nobody outranks it", () => {
  const catalog = ["audit_events:list", "custom:sweeps.run", "admin_users:list"];
  const over = (permissions: string[], role: (typeof roles)[number] | undefined) =>
    outranks({ permissions }, role, catalog);
  assert.equal(over(["*"], roleOf("security_admin")), false);
  assert.equal(over(["*"], roleOf("operator")), false);
  assert.equal(over(["audit_events:list"], roleOf("operator")), true);
  assert.equal(over(catalog, roleOf("operator")), false);
  assert.equal(over(catalog, roleOf("security_admin")), true);
  // A removed permission's key stays in a stored role and grants nothing.
  const older = { name: "older", label: "Older", permissions: ["audit_events:list", "removed_cases:list"] };
  assert.equal(over(["audit_events:list"], older), false);
  assert.equal(over(["admin_users:list"], older), true);
});

test("permissions read All for the wildcard, else how many of the catalog's keys the role holds", () => {
  const catalog = ["audit_events:list", "custom:sweeps.run", "admin_users:list"];
  assert.equal(grantsText(roleOf("security_admin"), catalog), "All");
  assert.equal(grantsText(roleOf("operator"), catalog), "2 of 3");
  assert.equal(grantsText(roleOf("auditor"), catalog), "1 of 3");
  assert.equal(grantsText(undefined, catalog), "");
  assert.equal(sessionsText(2), "2 open");
  assert.equal(sessionsText(0), "None");
});

test("each action shows only for the key that runs it, and says why it cannot run", () => {
  const all = { permissions: ["*"] };
  const other = { self: false, outranked: false, lastAdmin: false, otherSessions: 2 };
  assert.deepEqual(userActs(all, other), [
    { id: "edit", label: "Edit", note: "" },
    { id: "reset", label: "Reset 2FA", note: "" },
    { id: "end", label: "End sessions", note: "" },
    { id: "delete", label: "Delete", note: "" },
  ]);
  // Nobody resets their own second factor, whatever they hold; their own sessions need no key.
  assert.deepEqual(
    userActs(all, { ...other, self: true }).map((act) => act.id),
    ["edit", "end", "delete"],
  );
  assert.deepEqual(userActs({ permissions: [] }, { ...other, self: true, otherSessions: 0 }), [
    { id: "end", label: "End other sessions", note: "None open" },
  ]);
  assert.deepEqual(
    userActs(all, { ...other, lastAdmin: true }).find((act) => act.id === "delete"),
    { id: "delete", label: "Delete", note: "Last admin" },
  );
  assert.ok(userActs(all, { ...other, outranked: true }).every((act) => act.note === "Outranks you"));
  // One key each: the others stay absent.
  for (const [key, id] of [
    ["admin_users:edit", "edit"],
    ["custom:twofa.reset", "reset"],
    ["custom:sessions.manage", "end"],
    ["admin_users:delete", "delete"],
  ]) {
    assert.deepEqual(
      userActs({ permissions: [key] }, other).map((act) => act.id),
      [id],
      key,
    );
  }
  assert.deepEqual(userActs({ permissions: ["admin_users:list", "admin_users:show"] }, other), []);
});

test("an invitation needs a valid email and the resource's password rule, before it is sent", () => {
  assert.equal(inviteRefusal({ email: "new@example.com", password: "Abcdefghij12" }), "");
  assert.equal(inviteRefusal({ email: "nope", password: "Abcdefghij12" }), "Enter a valid email");
  assert.equal(
    inviteRefusal({ email: "new@example.com", password: "abcdefghij12" }),
    "Use 12+ characters with upper, lower, digit",
  );
  // The resource refuses under 12 (src/resources/adminuser.ts), so the form does too.
  assert.equal(
    inviteRefusal({ email: "new@example.com", password: "Abcdefghi12" }),
    "Use 12+ characters with upper, lower, digit",
  );
  assert.equal(
    inviteRefusal({ email: "new@example.com", password: "Abc1" }),
    "Use 12+ characters with upper, lower, digit",
  );
  // An edit keeps the password when it is left empty.
  assert.equal(inviteRefusal({ email: "new@example.com", password: "" }, true), "");
});
