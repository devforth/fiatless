import express from "express";
import AdminForth from "adminforth";
import {
  approvalSettingsDecision,
  parseApprovalSettings,
  parsePayoutDecision,
  payoutDecisionAudit,
  toApprovalSettingsRequest,
  toPayoutDecisionRequest,
} from "../../custom/shared/payoutApproval.js";
import { decidePayout, payoutApproval, send, setPayoutApproval } from "./publicApi.js";
import { route } from "./route.js";

// The backend takes the person from the audit row each change writes first, and changes nothing the row does not record.
export function initPayoutApprovalApi(app: express.Application, admin: AdminForth) {
  route(app, admin, {
    method: "get",
    path: "/payout-approval",
    key: "custom:payout_limits.configure",
    handle: async ({ res }) => send(res, await payoutApproval()),
  });

  route(app, admin, {
    method: "post",
    path: "/payout-approval",
    key: "custom:payout_limits.configure",
    parse: (req) => parseApprovalSettings(req.body),
    stepUp: true,
    audit: (settings) => ({
      action: "payout_approval.configure",
      targetType: "payout_approval",
      targetId: "install",
      after: approvalSettingsDecision(settings),
    }),
    handle: async ({ res, value, auditEventId }) =>
      send(res, await setPayoutApproval(toApprovalSettingsRequest(value, auditEventId))),
  });

  // An approval sends money and asks a fresh code; a rejection sends nothing and asks none.
  for (const approve of [true, false]) {
    route(app, admin, {
      method: "post",
      path: `/withdrawals/:withdrawalId/${approve ? "approve" : "reject"}`,
      key: "custom:withdrawals.approve",
      parse: (req) => parsePayoutDecision(req.params?.withdrawalId, approve, req.body),
      stepUp: approve,
      audit: (decision) => ({
        action: approve ? "withdrawals.approve" : "withdrawals.reject",
        targetType: "withdrawal",
        targetId: decision.withdrawal_id,
        after: payoutDecisionAudit(decision),
      }),
      handle: async ({ res, value, auditEventId }) =>
        send(res, await decidePayout(value.withdrawal_id, approve, toPayoutDecisionRequest(value, auditEventId))),
    });
  }
}
