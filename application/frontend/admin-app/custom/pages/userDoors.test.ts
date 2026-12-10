import { button, drawn, mountPage, openDialog, settle } from "../standin/mount.js";
import { adminForthApi, navigations, type AdminForthApiRequest } from "../standin/spa.js";
import { alerts } from "../standin/adminforth.js";

import assert from "node:assert/strict";
import test from "node:test";

const created: AdminForthApiRequest[] = [];
// The accounts list, the role options Invite offers, and what a create answers.
const users = (create: unknown) => (request: AdminForthApiRequest) => {
  if (request.path === "/get_resource_data")
    return {
      data:
        request.body.resourceId === "admin_users"
          ? [{ id: "1", email: "owner@example.invalid", role: "security_admin" }]
          : [],
    };
  if (request.path === "/get_resource_foreign_data")
    return {
      items: [
        { value: "operator", label: "Operator" },
        { value: "observer", label: "Observer" },
      ],
    };
  if (request.path === "/create_record") {
    created.push(request);
    return create;
  }
  return undefined;
};

test("Invite is drawn only with the create key, and creates the account with the first password its owner replaces", async () => {
  const without = await mountPage("pages/Users.vue", { keys: ["admin_users:list"], adminForth: users({ ok: true }) });
  assert.ok(without.text().includes("owner@example.invalid"));
  assert.equal(drawn(without, "Invite"), false);

  const page = await mountPage("pages/Users.vue", {
    keys: ["admin_users:list", "admin_users:create"],
    adminForth: users({ error: "This email is already used" }),
  });
  await button(page, "Invite")!.trigger("click");
  await settle();
  const dialog = openDialog();
  assert.equal((dialog.find("#users-role").element as HTMLSelectElement).value, "observer", "least privilege first");
  await dialog.find("#users-email").setValue("ops@example.invalid");
  await dialog.find("#users-pw").setValue("First-Password-2026");
  await dialog.find("form").trigger("submit");
  await settle();
  assert.deepEqual(
    created.map((request) => [request.path, request.body]),
    [
      [
        "/create_record",
        {
          resourceId: "admin_users",
          record: { email: "ops@example.invalid", role: "observer", password: "First-Password-2026" },
        },
      ],
    ],
  );
  assert.equal(openDialog().find('[role="alert"]').text(), "This email is already used");
});

test("The first-password page sets the account's own password through its route and keeps the route's rule", async () => {
  const page = await mountPage("pages/SetPassword.vue", {
    keys: [],
    adminForth: { "/first-password": { error: "Choose a password other than the first one." } },
  });
  // The S page column, as every page's: the card keeps the sign-in card's width inside it.
  assert.ok(page.find("main").classes().includes("max-w-[1280px]"));
  const field = page.find("#new-password");
  // The route's rule (firstPassword.ts PASSWORD_MIN_LENGTH and PASSWORD_PATTERN), as the browser checks it before sending.
  assert.equal(field.attributes("minlength"), "12");
  assert.equal(`^${field.attributes("pattern")}$`, "^(?=.*[A-Z])(?=.*[a-z])(?=.*[0-9]).+$");
  await field.setValue("Own-Password-2027");
  await page.find("form").trigger("submit");
  await settle();
  assert.deepEqual(
    adminForthApi.calls.map((request) => [request.path, request.method, request.body]),
    [["/first-password", "POST", { password: "Own-Password-2027" }]],
  );
  assert.equal(page.find('[role="alert"]').text(), "Choose a password other than the first one.");
  assert.deepEqual(navigations, []);

  adminForthApi.answer = () => ({ ok: true });
  await page.find("form").trigger("submit");
  await settle();
  assert.deepEqual(
    alerts.map((alert) => alert.variant),
    ["success"],
  );
  assert.deepEqual(navigations, [{ name: "login" }], "back to sign-in with the new password");
});
