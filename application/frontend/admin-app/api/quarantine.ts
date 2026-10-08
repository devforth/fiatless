import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { CONSOLE_API_BASE, isUuid, requireAction } from "./fiatless.js";

// Items a lane set aside after failing the same way five times in a row; the lane moved on without them.
// The newest 100: the rest appear as these are returned.
export const SET_ASIDE_SQL = `
  SELECT q.id, q.lane, q.item_id, q.chain_asset_id, q.blockchain_id,
         chain.name AS chain_name, chain.network,
         q.failure_code, q.consecutive_failures, q.first_failed_at, q.quarantined_at
    FROM public.lane_item_quarantine AS q
    JOIN public.blockchains AS chain ON chain.id = q.blockchain_id
   WHERE q.status = 'operator_attention'
   ORDER BY q.quarantined_at DESC, q.id
   LIMIT 100
`;

const CASE_SQL = `
  SELECT lane, item_id, chain_asset_id, failure_code, consecutive_failures
    FROM public.lane_item_quarantine
   WHERE id = $1 AND status = 'operator_attention'
`;

// The lane's next claim takes the item again. The Go suite runs this exact text as the console's role.
export const RETURN_SQL = `DELETE FROM public.lane_item_quarantine WHERE id = $1 AND status = 'operator_attention' RETURNING id`;

export function initQuarantineApi(app: express.Application, admin: AdminForth) {
  const client = () => admin.resource("wallets").dataConnector.client;
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  const request = (req: IAdminUserExpressRequest) => req as unknown as express.Request;
  // DB errors can name columns and roles: log the cause, answer with a state.
  const unavailable = (res: express.Response, error: unknown) => {
    console.error(`set-aside items query failed: ${error instanceof Error ? error.message : String(error)}`);
    res.status(503).json({ error: "Set-aside items are unavailable" });
  };
  const gone = (res: express.Response) =>
    res.status(409).json({ error: "This item is back in its lane already, or does not exist" });

  app.get(
    `${CONSOLE_API_BASE}/set-aside-items`,
    admin.express.authorize(
      requireAction("custom:balances.read", async (_req, res) => {
        res.setHeader("Cache-Control", "no-store");
        try {
          const { rows } = await client().query(SET_ASIDE_SQL, []);
          res.json({ items: rows });
        } catch (error: unknown) {
          unavailable(res, error);
        }
      }),
    ),
  );

  // Audit first, as at every console door; the audit names the item, which the delete then erases.
  app.post(
    `${CONSOLE_API_BASE}/set-aside-items/:id/return`,
    admin.express.authorize(
      requireAction("custom:lane_items.return", async (req, res) => {
        const id = request(req).params.id;
        if (!isUuid(id)) {
          res.status(400).json({ error: "Not a set-aside item id" });
          return;
        }
        try {
          const { rows } = await client().query(CASE_SQL, [id]);
          if (rows.length === 0) {
            gone(res);
            return;
          }
          const recorded = await guardWithAudit(auditEvents(), {
            adminUser: req.adminUser as never,
            action: "lane_items.return",
            targetType: "lane_item_quarantine",
            targetId: id,
            before: rows[0],
          });
          if (!recorded.ok) {
            res.status(503).json({ error: recorded.error });
            return;
          }
          const returned = await client().query(RETURN_SQL, [id]);
          if (returned.rows.length === 0) {
            gone(res);
            return;
          }
          res.json({ returned: id });
        } catch (error: unknown) {
          unavailable(res, error);
        }
      }),
    ),
  );
}
