import express from "express";
import AdminForth from "adminforth";
import { isUuid } from "./fiatless.js";
import { refused, route } from "./route.js";
import { reasonOf } from "../logSafe.js";

// Items a lane set aside after failing the same way five times in a row; the lane moved on without them.
// The newest 100: the rest appear as these are returned.
export const SET_ASIDE_SQL = `
  SELECT q.id, q.lane, q.item_id, q.chain_asset_id, q.blockchain_id,
         chain.name AS chain_name, chain.network,
         q.failure_code, q.consecutive_failures, q.first_failed_at, q.quarantined_at,
         CASE WHEN moved.payment_hold_id IS NULL THEN moved.kind ELSE 'held_payment' END AS move_kind,
         moved.payment_hold_id
    FROM public.lane_item_quarantine AS q
    JOIN public.blockchains AS chain ON chain.id = q.blockchain_id
    LEFT JOIN public.withdrawals AS moved ON q.lane = 'payout' AND moved.id = q.item_id
   WHERE q.quarantined_at IS NOT NULL
   ORDER BY q.quarantined_at DESC, q.id
   LIMIT 100
`;

const CASE_SQL = `
  SELECT lane, item_id, chain_asset_id, failure_code, consecutive_failures
    FROM public.lane_item_quarantine
   WHERE id = $1 AND quarantined_at IS NOT NULL
`;

// The lane's next claim takes the item again. The Go suite runs this exact text as the console's role.
export const RETURN_SQL = `DELETE FROM public.lane_item_quarantine WHERE id = $1 AND quarantined_at IS NOT NULL RETURNING id`;

// What an operator reads when the item is not set aside any more.
export const ALREADY_RETURNED = "This item is already being retried, or does not exist";

export function initQuarantineApi(app: express.Application, admin: AdminForth) {
  const client = () => admin.resource("wallets").dataConnector.client;
  // DB errors can name columns and roles: log the cause, answer with a state.
  const unavailable = (error: unknown) => {
    console.error(`set-aside items query failed: ${reasonOf(error)}`);
    return { status: 503, error: "Set-aside items are unavailable" };
  };

  route(app, admin, {
    method: "get",
    path: "/set-aside-items",
    key: "custom:balances.read",
    handle: async ({ res }) => {
      try {
        const { rows } = await client().query(SET_ASIDE_SQL, []);
        res.json({ items: rows });
      } catch (error: unknown) {
        const { status, error: text } = unavailable(error);
        res.status(status).json({ error: text });
      }
    },
  });

  // Audit first, as at every console door; the audit names the item, which the delete then erases.
  route(app, admin, {
    method: "post",
    path: "/set-aside-items/:id/return",
    key: "custom:lane_items.return",
    parse: async (req) => {
      const id = req.params.id;
      if (!isUuid(id)) return refused("Not a set-aside item id");
      try {
        const { rows } = await client().query(CASE_SQL, [id]);
        return rows.length === 0
          ? refused(ALREADY_RETURNED, 409)
          : { ok: true, value: { id, before: rows[0] as Record<string, unknown> } };
      } catch (error: unknown) {
        const { status, error: text } = unavailable(error);
        return refused(text, status);
      }
    },
    audit: ({ id, before }) => ({
      action: "lane_items.return",
      targetType: "lane_item_quarantine",
      targetId: id,
      before,
    }),
    handle: async ({ res, value: { id } }) => {
      try {
        const returned = await client().query(RETURN_SQL, [id]);
        if (returned.rows.length === 0) {
          res.status(409).json({ error: ALREADY_RETURNED });
          return;
        }
        res.json({ returned: id });
      } catch (error: unknown) {
        const { status, error: text } = unavailable(error);
        res.status(status).json({ error: text });
      }
    },
  });
}
