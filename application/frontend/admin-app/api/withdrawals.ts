import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import {
  parseWithdrawalSubmission,
  toCreateWithdrawalRequest,
  type WithdrawalSubmission,
} from "../custom/withdrawalForm.js";
// The import cycle with fiatless.ts is inert: neither side runs anything at load time.
import { CONSOLE_API_BASE, proxyToFiatless, requireAction } from "./fiatless.js";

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

export function initWithdrawalsApi(app: express.Application, admin: AdminForth) {
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  const queryOf = (req: IAdminUserExpressRequest) =>
    ((req as unknown as express.Request).query ?? {}) as Record<string, unknown>;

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
