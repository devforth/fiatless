import assert from "node:assert/strict";
import test from "node:test";
import { initAssetsApi } from "./assets.js";
import { initEvmFeesApi } from "./evmFees.js";
import { initInternalApi } from "./fiatless.js";
import { initHeldPaymentsApi } from "./heldPayments.js";
import { initPayoutApprovalApi } from "./payoutApproval.js";
import { CONSOLE_API_BASE, type RouteHandler } from "./route.js";
import { STEP_UP_REQUIRED } from "../../custom/shared/stepUp.js";

const ID = "6c1f9a52-3d4e-4f60-8a71-92b3c4d5e6f7";

// The doors that ask for a fresh second factor: a payout's approval, a held payment sent to an address, the approval mode
// and limits, price sources, and confirmation and fee policy. Each answers 428 to a session with no fresh code, before
// anything is recorded or sent; listing a token or a coin with no price sources does not ask, nor does rejecting a payout
// or releasing a held payment, which send nothing out.
test("each money door asks for a fresh second-factor code before anything is recorded", async () => {
  const routes = new Map<string, RouteHandler>();
  const recorded: unknown[] = [];
  const app = {
    get: (path: string, handler: RouteHandler) => routes.set(`GET ${path}`, handler),
    post: (path: string, handler: RouteHandler) => routes.set(`POST ${path}`, handler),
  } as never;
  const admin = {
    express: { authorize: (handler: RouteHandler) => handler },
    getPluginByClassName: () => ({ verify: async () => ({ error: "Confirmation result is required" }) }),
    resource: () => ({ create: async (row: unknown) => (recorded.push(row), { ok: true }) }),
  } as never;
  initPayoutApprovalApi(app, admin);
  initHeldPaymentsApi(app, admin);
  initAssetsApi(app, admin, "testnet");
  initInternalApi(app, admin);
  initEvmFeesApi(app, admin);

  const call = async (path: string, params: Record<string, string>, body: unknown) => {
    let status = 200;
    let answer: unknown;
    const res = {
      status: (code: number) => ((status = code), res),
      json: (value: unknown) => ((answer = value), res),
      setHeader: () => res,
      append: () => res,
    };
    const handler = routes.get(`POST ${CONSOLE_API_BASE}${path}`);
    assert.ok(handler, `no door ${path}`);
    await handler(
      {
        adminUser: { pk: "u1", dbUser: { id: "u1" }, permissions: ["*"] },
        params,
        query: {},
        body,
        headers: {},
      } as never,
      res as never,
    );
    return { status, code: (answer as { code?: unknown } | undefined)?.code };
  };
  const reason = "a reason";
  const limits = {
    mode: "auto",
    destination_24h_usd: "5000",
    install_hour_usd: "10000",
    install_day_usd: "25000",
    install_hour_payouts: 60,
    install_day_payouts: 500,
    new_destinations_24h_usd: "1000",
    known_after_days: 3,
    reason,
  };
  for (const [path, params, body] of [
    ["/payout-approval", {}, limits],
    ["/withdrawals/:withdrawalId/approve", { withdrawalId: ID }, { reason }],
    ["/held-payments/:id/send", { id: ID }, { status: "waiting", address: "TX", reason }],
    ["/coins/:coinId/rate-sources", { coinId: ID }, { rate_sources: { kraken: "XXBTZUSD" }, reason }],
    ["/coins", {}, { code: "usdx", name: "USD X", symbol: "USDX", rate_sources: { kraken: "USDXUSD" } }],
    ["/rates/sources", {}, { coin_code: "btc", provider: "kraken", enabled: false, reason }],
    [
      "/networks/:networkId/confirmation-policy",
      { networkId: ID },
      { required_confirmation_count: 6, change_reason: reason },
    ],
    [
      "/networks/:networkId/fee-policy",
      { networkId: ID },
      { maximum_gas_limit: 1, maximum_fee_per_gas_atomic: "1", maximum_total_fee_atomic: "1", change_reason: reason },
    ],
  ] as const) {
    assert.deepEqual(await call(path, params, body), { status: 428, code: STEP_UP_REQUIRED }, path);
  }
  assert.deepEqual(recorded, [], "a door asked for a code recorded a row");

  // A coin with no price sources sets no price: its create asks for no code (it then has no backend, so 503).
  const bare = await call("/coins", {}, { code: "usdx", name: "USD X", symbol: "USDX", rate_sources: {} });
  assert.notEqual(bare.status, 428);
  // A rejection and a release send nothing out: each records its row and goes to the backend with no code.
  for (const [path, params, body] of [
    ["/withdrawals/:withdrawalId/reject", { withdrawalId: ID }, { reason }],
    ["/held-payments/:id/release", { id: ID }, { status: "waiting", reason }],
  ] as const) {
    const before: number = recorded.length;
    assert.notEqual((await call(path, params, body)).status, 428);
    assert.equal(recorded.length, before + 1, `${path} recorded no audit row before it went on`);
  }
});
