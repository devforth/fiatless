import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import {
  parseWithdrawalSubmission,
  toCreateWithdrawalRequest,
  type WithdrawalSubmission,
} from "../custom/withdrawalForm.js";
// fiatless.ts imports this module to register it; nothing on either side runs
// at load time, so the cycle is inert.
import { CONSOLE_API_BASE, proxyToFiatless, requireAction } from "./fiatless.js";

/**
 * The recorded half of a console withdrawal: every field that decides where
 * the money goes, and the operator's own words for why. The withdrawal does
 * not exist when this is written, so its id cannot be the target; the
 * submission id is the backend's Idempotency-Key, and the backend's
 * idempotency_keys row for that key (resource_type, resource_id) names the
 * withdrawal it created. That is the join from this row to the money.
 */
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

export function initWithdrawalsApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  const queryOf = (req: IAdminUserExpressRequest) =>
    ((req as unknown as express.Request).query ?? {}) as Record<string, unknown>;

  // Read-only catalog for the dialog's asset select. Assets are scoped by
  // network, so the networks come too: "USDT" alone does not say which chain.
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

  // Idempotency.
  //
  // Where the key is minted decides what a retry can be matched against. A key
  // minted here, per HTTP request, would be fresh on every retry: a browser
  // that lost the response — the connection dropped between browser and
  // console, or between console and backend after the backend had committed —
  // would send the same withdrawal again under a new key, and the backend
  // would queue it twice. That is the exact failure the key exists to prevent,
  // so the key is minted once per SUBMISSION, in the dialog, at the moment the
  // operator reaches the confirmation step, and it lives as long as that
  // submission does: a double-click sends it twice and a retry after a network
  // failure sends it again. The backend replays its stored 202 for the same
  // key and body and answers 409 to the same key with a different body.
  //
  // This route is the enforcement point. It refuses a submission without a
  // well-formed key rather than minting one, because minting here would
  // quietly give the retry property back to chance; it records the key in the
  // audit row before the call goes out, so the row joins to the backend's
  // idempotency_keys row and through it to the withdrawal; and it is the only
  // place the header is set. withdrawals.test.ts pins all three.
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
        // Not req.body: the backend refuses unknown fields, and the console's
        // two (submission_id, reason) are not the backend's business.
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
