import assert from "node:assert/strict";
import type { AddressInfo } from "node:net";
import test from "node:test";

import express from "express";

import { closeApiDocs } from "./closedRoutes.js";

test("the API description and docs page answer 404 before AdminForth can serve them", async () => {
  const app = express();
  closeApiDocs(app, "/admin");
  app.use("/admin", (_req, res) => {
    res.status(200).send("served");
  });
  const server = app.listen(0);
  try {
    await new Promise((resolve) => server.once("listening", resolve));
    const base = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
    const status = async (path: string) => (await fetch(base + path)).status;

    assert.equal(await status("/admin/api/v1/openapi.json"), 404);
    assert.equal(await status("/admin/api-docs"), 404);
    assert.equal(await status("/admin/api-docs/scalar.js"), 404);
    // Anti-vacuity: the rest of the console still reaches its handler.
    assert.equal(await status("/admin/api/v1/other"), 200);
    assert.equal(await status("/admin/overview"), 200);
  } finally {
    server.close();
  }
});
