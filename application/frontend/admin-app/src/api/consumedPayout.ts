import express from "express";
import AdminForth from "adminforth";
import {
  consumedNonceAttestation,
  parseConsumedNonceSubmission,
  toConsumedNonceRequest,
} from "../../custom/shared/consumedNonce.js";
import { failConsumedNoncePayout, send } from "./publicApi.js";
import { route } from "./route.js";

// The backend takes the person from this audit row, by its id, and fails the payout only if the row records this decision.
export function initConsumedPayoutApi(app: express.Application, admin: AdminForth) {
  route(app, admin, {
    method: "post",
    path: "/withdrawals/:withdrawalId/fail-consumed-nonce",
    key: "custom:withdrawals.fail_consumed_nonce",
    parse: (req) => parseConsumedNonceSubmission(req.params?.withdrawalId, req.body),
    audit: (submission) => ({
      action: "withdrawals.fail_consumed_nonce",
      targetType: "withdrawal",
      targetId: submission.withdrawal_id,
      after: consumedNonceAttestation(submission),
    }),
    handle: async ({ res, value, auditEventId }) =>
      send(res, await failConsumedNoncePayout(value.withdrawal_id, toConsumedNonceRequest(value, auditEventId))),
  });
}
