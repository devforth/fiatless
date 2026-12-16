import test from "node:test";
import assert from "node:assert/strict";
import express from "express";

// Its own process (one per test file): the console is imported once, with a provider key set and the assistant off.
process.env.CONSOLE_ASSISTANT_ENABLED = "false";
process.env.ANTHROPIC_API_KEY = "test-not-a-key";
process.env.OPENAI_API_KEY = "test-not-a-key";
const { admin } = await import("./index.js");
admin.express.serve(express());

test("switched off with a key set, the console installs no assistant: no plugin, no button, no route", () => {
  const plugins = admin.activatedPlugins.map((plugin) => plugin.constructor.name);
  assert.ok(plugins.length > 0, "premise: the console's own plugins are listed");
  assert.ok(!plugins.includes("AdminForthAgentPlugin"));
  // The operator's own AI clients connect whether or not the assistant runs.
  assert.ok(plugins.includes("AdminForthMcpPlugin"));
  const header = admin.config.customization.globalInjections.header.map((injection) => injection.file);
  assert.ok(header.includes("@@/components/ModeBadge.vue"), "premise: the header injections are listed");
  assert.ok(!header.some((file) => /AssistantGate|ChatSurface/.test(file)), "the top bar draws the assistant's button");
  assert.match(String(admin.config.customization.spaServeDir), /\/\.spa\/console$/);
  const paths = admin.openApi.registeredSchemas.map((schema) => schema.path);
  assert.ok(paths.length > 0, "premise: the console's own endpoints are registered");
  assert.deepEqual(
    paths.filter((path) => /\/adminapi\/v1\/(agent|assistant)\//i.test(path)),
    [],
  );
});
