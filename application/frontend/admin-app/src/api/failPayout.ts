import express from "express";
import AdminForth from "adminforth";
import { failPayoutDecision, parseFailPayoutSubmission, toFailPayoutRequest } from "../../custom/shared/failPayout.js";
import { failPayout, send } from "./publicApi.js";
import { route } from "./route.js";

// The backend takes the person from this audit row, by its id, and fails the payout only if the row records this decision.
export function initFailPayoutApi(app: express.Application, admin: AdminForth) {
  route(app, admin, {
    method: "post",
    path: "/withdrawals/:withdrawalId/fail",
    key: "custom:withdrawals.fail",
    parse: (req) => parseFailPayoutSubmission(req.params?.withdrawalId, req.body),
    audit: (submission) => ({
      action: "withdrawals.fail",
      targetType: "withdrawal",
      targetId: submission.withdrawal_id,
      after: failPayoutDecision(submission),
    }),
    handle: async ({ res, value, auditEventId }) =>
      send(res, await failPayout(value.withdrawal_id, toFailPayoutRequest(value, auditEventId))),
  });
}
