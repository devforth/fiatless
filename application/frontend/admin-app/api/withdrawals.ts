import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { networkTitle } from "../custom/chainHue.js";
import {
  destinationTypeFor,
  FEE_POLICIES,
  ownAddressOf,
  parseWithdrawalSubmission,
  takesFeePolicy,
  usesDestinationTag,
  validateAddress,
  validateAmount,
  type AssetOption,
  type WithdrawalSubmission,
} from "../custom/withdrawalForm.js";
// The import cycle with fiatless.ts is inert: neither side runs anything at load time.
import { CONSOLE_API_BASE, isUuid, onMainnet, requireAction } from "./fiatless.js";
import { CATALOG_ASSETS_SQL, CATALOG_NETWORKS_SQL } from "./catalog.js";
import { createPayout, estimatePayoutFee, payoutWaitingReason, runningAssets, send, type RunningAsset } from "./publicApi.js";
import { RECEIVE_KEY } from "../custom/treasuryReceive.js";
import { sessionCan } from "../permissions.js";
import { readShortfalls } from "./overview.js";

// The withdrawal has no id yet: the submission id (the Idempotency-Key) joins this row to it via idempotency_keys.
export function withdrawalAudit(
  adminUser: IAdminUserExpressRequest["adminUser"],
  submission: WithdrawalSubmission,
) {
  return {
    adminUser: adminUser as never,
    action: "withdrawals.create",
    targetType: "withdrawal",
    targetId: submission.submission_id,
    after: {
      idempotency_key: submission.submission_id,
      asset_id: submission.asset_id,
      amount: submission.amount,
      destination: { ...submission.destination },
      fee_policy: submission.fee_policy,
      reason: submission.reason,
    },
  };
}

type Row = Record<string, unknown>;

// New payout's choices: each asset the backend can pay out now, named by the console's own catalog rows. The family
// code that decides the XRPL tag and the floors comes from those rows, never from a public field.
export function payoutOptions(networks: Row[], assets: Row[], running: RunningAsset[]): AssetOption[] {
  const payable = new Set(running.filter((asset) => asset.withdraw).map((asset) => asset.id));
  const byId = new Map(networks.map((network) => [String(network.id), network]));
  const options: AssetOption[] = [];
  for (const asset of assets) {
    const network = byId.get(String(asset.network_id));
    if (!network || !payable.has(String(asset.id))) continue;
    const name = String(network.name);
    const chainCode = String(network.chain_code);
    const symbol = String(asset.symbol);
    options.push({
      value: String(asset.id), label: `${symbol} · ${name}`, symbol, coinCode: String(asset.coin_code), network: name,
      networkTitle: networkTitle(name, network.network), chain: name, networkId: String(network.id), chainCode,
      standard: String(asset.standard), decimals: typeof asset.decimals === "number" ? asset.decimals : null,
      usesTag: usesDestinationTag(chainCode), destinationType: destinationTypeFor(asset.standard),
      takesFeePolicy: takesFeePolicy(chainCode),
    });
  }
  return options.sort((a, b) => a.network.localeCompare(b.network) || a.symbol.localeCompare(b.symbol));
}

// Case folds on every family: a false warning costs a second look, a missed one a fake customer payment.
const OWN_ADDRESS_SQL = `
  SELECT lower(btrim(meta.main_wallet)) = lower($2) AS treasury,
         (SELECT deposit.external_id FROM public.deposit_wallets AS deposit
           WHERE deposit.blockchain_id = $1 AND lower(deposit.address) = lower($2)
           ORDER BY deposit.created_at LIMIT 1) AS customer,
         chain.name AS chain_name, chain.network
    FROM public.blockchains AS chain
    LEFT JOIN public.wallet_meta AS meta ON meta.blockchain_id = chain.id
   WHERE chain.id = $1
`;

export const PAYOUT_SQL = `SELECT blockchain_id, chain_asset_id, status FROM public.withdrawals WHERE id = $1 AND kind = 'payout'`;

export function initWithdrawalsApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  const queryOf = (req: IAdminUserExpressRequest) =>
    ((req as unknown as express.Request).query ?? {}) as Record<string, unknown>;
  const query = async (sql: string, params: unknown[] = []) =>
    (await admin.resource("wallets").dataConnector.client.query(sql, params)).rows as Row[];

  // A queued payout's own page says why it waits, as the merchant API reads it, and what its asset's queue is short, as
  // Home does; the shortfall is unknown (null) without the balances key, and so is a reason the backend did not answer.
  app.get(
    `${CONSOLE_API_BASE}/withdrawals/:id/shortfall`,
    admin.express.authorize(
      requireAction("withdrawals:show", async (req, res) => {
        const id = (req as unknown as express.Request).params?.id;
        if (!isUuid(id)) {
          res.status(400).json({ error: "Not a payout id" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        const canTopUp = sessionCan(req.adminUser, RECEIVE_KEY);
        try {
          const [payout] = await query(PAYOUT_SQL, [id]);
          if (!payout) {
            res.status(404).json({ error: "No such payout" });
            return;
          }
          const waiting = payout.status !== "queued" ? null : await payoutWaitingReason(id).catch((error: unknown) => {
            console.error(`payout waiting reason failed: ${error instanceof Error ? error.message : String(error)}`);
            return null;
          });
          if (!sessionCan(req.adminUser, "custom:balances.read")) {
            res.json({ shortfalls: null, can_top_up: canTopUp, waiting_reason: waiting });
            return;
          }
          const shortfalls = payout.status !== "queued" ? [] : (await readShortfalls(query)).filter((item) =>
            item.network_id === payout.blockchain_id && item.asset_id === payout.chain_asset_id);
          res.json({ shortfalls, can_top_up: canTopUp, waiting_reason: waiting });
        } catch (error: unknown) {
          // DB and backend errors can name columns, roles and hosts: log the cause, answer with a state.
          console.error(`payout shortfall failed: ${error instanceof Error ? error.message : String(error)}`);
          res.status(503).json({ error: "The payout's shortfall is unavailable" });
        }
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/withdrawals/options`,
    admin.express.authorize(
      requireAction("custom:withdrawals.create", async (_req, res) => {
        res.setHeader("Cache-Control", "no-store");
        try {
          const [networks, assets, running] = await Promise.all([
            query(CATALOG_NETWORKS_SQL, [onMainnet()]), query(CATALOG_ASSETS_SQL, [onMainnet(), null]), runningAssets(),
          ]);
          res.json({ assets: payoutOptions(networks, assets, running) });
        } catch (error: unknown) {
          // DB and backend errors can name columns, roles and hosts: log the cause, answer with a state.
          console.error(`payout options failed: ${error instanceof Error ? error.message : String(error)}`);
          res.status(503).json({ error: "The assets a payout can use are unavailable" });
        }
      }),
    ),
  );

  // The New payout form's fee line and whether the treasury can take the payout now, priced by the network's payout
  // lane as a dry run; the treasury's own figures only for a session that may read balances.
  app.get(
    `${CONSOLE_API_BASE}/withdrawals/fee-estimate`,
    admin.express.authorize(
      requireAction("custom:withdrawals.create", async (req, res) => {
        const query = queryOf(req);
        const amount = validateAmount(query.amount);
        const address = validateAddress(query.address);
        const feePolicy = typeof query.fee_policy === "string" && query.fee_policy !== "" ? query.fee_policy : null;
        if (!isUuid(query.asset_id) || !amount.ok || !address.ok ||
          (feePolicy !== null && !(FEE_POLICIES as readonly string[]).includes(feePolicy))) {
          res.status(400).json({ error: "An asset id, an address and an amount are required" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        const answer = await estimatePayoutFee({ asset_id: query.asset_id, address: address.value, amount: amount.value, fee_policy: feePolicy });
        if (answer.status === 200 && !sessionCan(req.adminUser, "custom:balances.read")) {
          answer.body = { ...answer.body, payable: null, has: null };
        }
        send(res, answer);
      }),
    ),
  );

  // Only those who may create a payout learn whether an address is ours.
  app.get(
    `${CONSOLE_API_BASE}/withdrawals/destination-check`,
    admin.express.authorize(
      requireAction("custom:withdrawals.create", async (req, res) => {
        const query = queryOf(req);
        const address = typeof query.address === "string" ? query.address.trim() : "";
        if (!isUuid(query.network_id) || address === "" || address.length > 256) {
          res.status(400).json({ error: "A network id and an address are required" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        try {
          const { rows } = await admin.resource("wallets").dataConnector.client.query(OWN_ADDRESS_SQL, [query.network_id, address]);
          res.json(ownAddressOf(rows[0]));
        } catch (error: unknown) {
          // DB errors can name columns and roles: log the cause, answer with a state.
          console.error(`destination check failed: ${error instanceof Error ? error.message : String(error)}`);
          res.status(503).json({ error: "The destination check is unavailable" });
        }
      }),
    ),
  );

  // The Idempotency-Key is minted once per submission in the dialog, so a retry reuses it; minting here would queue duplicates.
  // So this route refuses a missing key instead of minting one, audits it first, and is the only caller of createPayout.
  app.post(
    `${CONSOLE_API_BASE}/withdrawals`,
    admin.express.authorize(
      requireAction("custom:withdrawals.create", async (req, res) => {
        const parsed = parseWithdrawalSubmission((req as unknown as express.Request).body);
        if (!parsed.ok) {
          res.status(400).json({ error: parsed.error });
          return;
        }
        const submission = parsed.value;
        const recorded = await guardWithAudit(auditEvents(), withdrawalAudit(req.adminUser, submission));
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        // Not req.body: the backend refuses unknown fields such as submission_id and reason.
        send(res, await createPayout(submission));
      }),
    ),
  );
}
