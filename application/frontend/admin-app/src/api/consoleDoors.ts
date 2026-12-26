import express from "express";
import AdminForth from "adminforth";
import {
  CAPABILITY_DOOR,
  CLEAR_HALT_DOOR,
  HOLD_SENDS_DOOR,
  RELEASE_PAYOUT_DOOR,
  RESOLVE_CASE_DOOR,
  SKIP_UNREADABLE_DOOR,
  capabilityDecision,
  caseDecision,
  doorRequest,
  parseCapabilitySubmission,
  parseCaseSubmission,
  parseReasonSubmission,
  parseSendsSubmission,
  parseSkipSubmission,
  sendsDecision,
} from "../../custom/shared/consoleDoors.js";
import {
  clearNetworkHalt,
  payoutSends,
  releaseRepeatedPayout,
  resolveCase,
  send,
  setAssetCapability,
  setPayoutSends,
  skipUnreadable,
} from "./publicApi.js";
import { route } from "./route.js";
import { ACTOR_KEY } from "./treasuryIncidents.js";
import { sessionCan } from "../permissions.js";

// The doors that replaced CLI commands. The backend takes the person from the audit row each writes first, and changes
// nothing that row does not record.
export function initConsoleDoorsApi(app: express.Application, admin: AdminForth) {
  route(app, admin, {
    method: "post",
    path: "/networks/:networkId/clear-halt",
    key: CLEAR_HALT_DOOR,
    parse: (req) => parseReasonSubmission(req.params?.networkId, req.body, "network"),
    audit: ({ id, reason }) => ({
      action: "scanners.clear_halt",
      targetType: "blockchain",
      targetId: id,
      after: { reason },
    }),
    handle: async ({ res, value, auditEventId }) =>
      send(res, await clearNetworkHalt(value.id, doorRequest({ reason: value.reason }, auditEventId))),
  });

  route(app, admin, {
    method: "post",
    path: "/networks/:networkId/skip-unreadable",
    key: SKIP_UNREADABLE_DOOR,
    parse: (req) => parseSkipSubmission(req.params?.networkId, req.body),
    // Not "block_hash" or "tx_hash": the trail redacts any key naming a hash, and the backend reads these back.
    audit: ({ network_id, ...decision }) => ({
      action: "scanners.skip_unreadable",
      targetType: "blockchain",
      targetId: network_id,
      after: decision,
    }),
    handle: async ({ res, value, auditEventId }) => {
      const { network_id, block, transaction, ...decision } = value;
      send(
        res,
        await skipUnreadable(
          network_id,
          doorRequest({ block_hash: block, tx_hash: transaction, ...decision }, auditEventId),
        ),
      );
    },
  });

  route(app, admin, {
    method: "post",
    path: "/cases/:caseId/resolve",
    key: RESOLVE_CASE_DOOR,
    parse: (req) => parseCaseSubmission(req.params?.caseId, req.body),
    audit: (submission) => ({
      action: "cases.resolve",
      targetType: "outbound_reconciliation_case",
      targetId: submission.case_id,
      after: caseDecision(submission),
    }),
    handle: async ({ res, value, auditEventId }) =>
      send(res, await resolveCase(value.case_id, doorRequest(caseDecision(value), auditEventId))),
  });

  route(app, admin, {
    method: "post",
    path: "/assets/:assetId/capability",
    key: CAPABILITY_DOOR,
    parse: (req) => parseCapabilitySubmission(req.params?.assetId, req.body),
    audit: (submission) => ({
      action: "assets.capability",
      targetType: "chain_asset",
      targetId: submission.asset_id,
      after: capabilityDecision(submission),
    }),
    handle: async ({ res, value, auditEventId }) =>
      send(res, await setAssetCapability(value.asset_id, doorRequest(capabilityDecision(value), auditEventId))),
  });

  // Whoever reads payouts sees why every queued one waits; who held them is a person's email, for audit readers alone.
  route(app, admin, {
    method: "get",
    path: "/payout-sends",
    key: "withdrawals:list",
    handle: async ({ req, res }) => {
      const answer = await payoutSends();
      if (answer.status === 200 && !sessionCan(req.adminUser, ACTOR_KEY)) answer.body.by = null;
      send(res, answer);
    },
  });

  route(app, admin, {
    method: "post",
    path: "/payout-sends",
    key: HOLD_SENDS_DOOR,
    parse: (req) => parseSendsSubmission(req.body),
    audit: (submission) => ({
      action: "payouts.hold",
      targetType: "payout_sends",
      targetId: "every network",
      after: sendsDecision(submission),
    }),
    handle: async ({ res, value, auditEventId }) =>
      send(res, await setPayoutSends(doorRequest(sendsDecision(value), auditEventId))),
  });

  route(app, admin, {
    method: "post",
    path: "/withdrawals/:withdrawalId/release",
    key: RELEASE_PAYOUT_DOOR,
    parse: (req) => parseReasonSubmission(req.params?.withdrawalId, req.body, "payout"),
    audit: ({ id, reason }) => ({
      action: "payouts.release_repeated",
      targetType: "withdrawal",
      targetId: id,
      after: { reason },
    }),
    handle: async ({ res, value, auditEventId }) =>
      send(res, await releaseRepeatedPayout(value.id, doorRequest({ reason: value.reason }, auditEventId))),
  });
}
