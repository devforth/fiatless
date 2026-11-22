import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import {
  parseWithdrawalSubmission,
  toCreateWithdrawalRequest,
  type WithdrawalSubmission,
} from "../custom/withdrawalForm.js";
// The import cycle with fiatless.ts is inert: neither side runs anything at load time.
import { CONSOLE_API_BASE, isUuid, proxyToFiatless, requireAction } from "./fiatless.js";
import { ownAddressOf } from "../custom/withdrawalForm.js";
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
      source: "treasury",
      asset_id: submission.asset_id,
      amount: submission.amount,
      destination: { ...submission.destination },
      fee_policy: submission.fee_policy,
      reason: submission.reason,
    },
  };
}

/** Only the two paging parameters cross to the backend; anything else the browser sends stays here. */
function pageQuery(query: Record<string, unknown>): string {
  const forwarded = new URLSearchParams();
  for (const name of ["cursor", "limit"]) {
    const value = query[name];
    if (typeof value === "string" && value !== "") forwarded.set(name, value);
  }
  const text = forwarded.toString();
  return text === "" ? "" : `?${text}`;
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

export const PAYOUT_SQL = `SELECT blockchain_id, chain_asset_id, status FROM public.withdrawals WHERE id = $1`;

export function initWithdrawalsApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  const queryOf = (req: IAdminUserExpressRequest) =>
    ((req as unknown as express.Request).query ?? {}) as Record<string, unknown>;
  const query = async (sql: string, params: unknown[] = []) =>
    (await admin.resource("wallets").dataConnector.client.query(sql, params)).rows as Record<string, unknown>[];

  // A queued payout's own page says what its asset's queue is short, as Home does; unknown (null) without the balances key.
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
        if (!sessionCan(req.adminUser, "custom:balances.read")) {
          res.json({ shortfalls: null, can_top_up: canTopUp });
          return;
        }
        try {
          const [payout] = await query(PAYOUT_SQL, [id]);
          if (!payout) {
            res.status(404).json({ error: "No such payout" });
            return;
          }
          const shortfalls = payout.status !== "queued" ? [] : (await readShortfalls(query)).filter((item) =>
            item.network_id === payout.blockchain_id && item.asset_id === payout.chain_asset_id);
          res.json({ shortfalls, can_top_up: canTopUp });
        } catch (error: unknown) {
          // DB and backend errors can name columns, roles and hosts: log the cause, answer with a state.
          console.error(`payout shortfall failed: ${error instanceof Error ? error.message : String(error)}`);
          res.status(503).json({ error: "The payout's shortfall is unavailable" });
        }
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/assets`,
    admin.express.authorize(
      requireAction("custom:reference.read", async (req, res) => {
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(req, res, `/api/v1/assets${pageQuery(queryOf(req))}`, "GET");
      }),
    ),
  );

  app.get(
    `${CONSOLE_API_BASE}/networks`,
    admin.express.authorize(
      requireAction("custom:reference.read", async (req, res) => {
        res.setHeader("Cache-Control", "no-store");
        await proxyToFiatless(req, res, `/api/v1/networks${pageQuery(queryOf(req))}`, "GET");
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
  // So this route refuses a missing key instead of minting one, audits it first, and is the only place the header is set.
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
        await proxyToFiatless(
          { body: toCreateWithdrawalRequest(submission), adminUser: req.adminUser },
          res,
          "/api/v1/withdrawals",
          "POST",
          { "Idempotency-Key": submission.submission_id },
        );
      }),
    ),
  );
}
