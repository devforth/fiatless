import { button, mountPage, openDialog, settle } from "../standin/mount.js";
import { adminForthApi, type AdminForthApiRequest } from "../standin/spa.js";
import { confirmations } from "../standin/adminforth.js";
import { FULL_ACCESS_WARNING } from "../shared/aiClients.js";

import assert from "node:assert/strict";
import test from "node:test";

const URL = "https://console.example.com/admin/adminapi/v1/mcp";
const connection = (id: string, name: string, readOnly: boolean, oauthClientId: string | null = null) => ({
  id,
  name,
  createdAt: "2026-12-16T10:00:00.000Z",
  lastUsedAt: null,
  lastUsedByAgent: null,
  readOnly,
  oauthClientId,
});

// GET answers the listing; every write is kept and answered ok.
function page(serverReadOnly: boolean, connections: ReturnType<typeof connection>[]) {
  return mountPage("components/McpConnections.vue", {
    keys: [],
    adminForth: (request: AdminForthApiRequest) =>
      request.method === "GET"
        ? { authSecrets: connections, mcpUrl: URL, serverReadOnly }
        : request.method === "POST"
          ? { secret: "afmcp_abcdefghijklmnopqrstuvwxyz" }
          : { ok: true },
  });
}

const writes = () => adminForthApi.calls.filter((call) => call.method !== "GET");
const warned = (text: string) => FULL_ACCESS_WARNING.every((line) => text.includes(line));

test("without custom:mcp.full the page offers no full access, and a full connection reads as read-only", async () => {
  const view = await page(true, [connection("c1", "laptop", false), connection("c2", "desk", true)]);
  assert.ok(!button(view, /^Give full access/), "full access was offered without the key");
  assert.deepEqual(
    view.findAll(".s-chip").map((chip) => chip.text()),
    ["Read only", "Read only"],
    "a connection reads as full access without the key",
  );
  assert.ok(view.text().includes("your role does not hold full access"));
  assert.ok(!warned(view.text()));
  assert.ok(view.text().includes(URL));
  assert.ok(view.text().includes(`claude mcp add --transport http fiatless ${URL}`));
  // Claude Desktop and Claude on the web reach the console from Anthropic's servers (operate/connect/ai-clients.md).
  assert.ok(!view.text().includes("Claude Desktop"), "the page gives steps for a client the docs say not to connect");
});

test("a new auth secret is asked for read-only, and shown once", async () => {
  const view = await page(false, []);
  await button(view, "Create an auth secret…")!.trigger("click");
  await settle();
  const dialog = openDialog();
  await dialog.find("input").setValue("my laptop");
  await button(dialog, "Create")!.trigger("click");
  await settle();
  assert.deepEqual(writes(), [
    { method: "POST", path: "/mcp/auth-secrets", body: { name: "my laptop", readOnly: true } },
  ]);
  assert.ok(openDialog().text().includes("it is not shown again"));
});

test("an unnamed secret is refused on the page before any request", async () => {
  const view = await page(false, []);
  await button(view, "Create an auth secret…")!.trigger("click");
  await settle();
  await button(openDialog(), "Create")!.trigger("click");
  await settle();
  assert.deepEqual(writes(), []);
  assert.ok(openDialog().text().includes("Name the client"));
});

test("full access is given only after the warning is shown and ticked", async () => {
  const view = await page(false, [connection("c1", "laptop", true)]);
  await button(view, "Give full access… laptop")!.trigger("click");
  await settle();
  const dialog = openDialog();
  assert.ok(warned(dialog.text()), "the warning was not shown before full access");
  await button(dialog, "Give full access")!.trigger("click");
  await settle();
  assert.deepEqual(writes(), [], "full access was given without the box ticked");
  assert.ok(openDialog().text().includes("Tick the box first"));
  await openDialog().find('input[type="checkbox"]').setValue(true);
  await button(openDialog(), "Give full access")!.trigger("click");
  await settle();
  assert.deepEqual(writes(), [{ method: "PATCH", path: "/mcp/auth-secrets", body: { id: "c1", readOnly: false } }]);
});

test("every full-access connection carries the warning beside it, and can go back to read-only", async () => {
  const view = await page(false, [
    connection("c1", "laptop", false),
    connection("c2", "claude", false, "https://claude.ai/oauth/mcp-oauth-client-metadata"),
    connection("c3", "desk", true),
  ]);
  const notes = view.findAll('[role="note"]');
  assert.deepEqual(
    notes.map((note) => note.attributes("aria-label")),
    ["Full access of laptop", "Full access of claude"],
  );
  for (const note of notes) assert.ok(warned(note.text()));
  assert.ok(view.text().includes("Sign-in from claude.ai"));
  await button(view, "Make read-only laptop")!.trigger("click");
  await settle();
  assert.deepEqual(writes(), [{ method: "PATCH", path: "/mcp/auth-secrets", body: { id: "c1", readOnly: true } }]);
});

test("revoking asks first, and a refusal is shown", async () => {
  const view = await page(false, [connection("c1", "laptop", true)]);
  confirmations.answer = false;
  await button(view, "Revoke laptop")!.trigger("click");
  await settle();
  assert.deepEqual(writes(), []);
  confirmations.answer = true;
  adminForthApi.answer = (request) =>
    request.method === "DELETE" ? { error: "MCP auth secret not found" } : { authSecrets: [], mcpUrl: URL };
  await button(view, "Revoke laptop")!.trigger("click");
  await settle();
  assert.deepEqual(writes(), [{ method: "DELETE", path: "/mcp/auth-secrets", body: { id: "c1" } }]);
  assert.ok(view.text().includes("MCP auth secret not found"));
});
