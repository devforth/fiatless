import express from "express";
import AdminForth from "adminforth";
import { parseCountSubmission, type CountSubmission } from "../../custom/shared/treasuryCount.js";
import { countTreasury, send, treasury } from "./publicApi.js";
import { route, type DoorAudit } from "./route.js";

function treasuryCountAudit(submission: CountSubmission): DoorAudit {
  return {
    action: "treasury.count",
    targetType: "chain_asset",
    targetId: submission.chain_asset_id,
    after: {
      network_id: submission.network_id,
      position: submission.position,
      expected_gap: submission.expected_gap,
      reason: submission.reason,
    },
  };
}

export function initTreasuryApi(app: express.Application, admin: AdminForth) {
  route(app, admin, {
    method: "get",
    path: "/treasury",
    key: "custom:balances.read",
    handle: async ({ res }) => send(res, await treasury()),
  });

  // The backend reads this audit row by its id and takes the person from it, so the row goes first.
  route(app, admin, {
    method: "post",
    path: "/treasury/counts",
    key: "custom:treasury.count",
    parse: (req) => parseCountSubmission(req.body),
    audit: treasuryCountAudit,
    handle: async ({ res, value, auditEventId }) => send(res, await countTreasury(value, auditEventId)),
  });
}
