import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { actorOf, guardWithAudit, type ConsoleAuditSink } from "../consoleAudit.js";
import { readableText } from "../custom/treasuryCount.js";
import { CONSOLE_API_BASE, isUuid, requireAction } from "./fiatless.js";

// Symbol via the linked movement, keyed by its transaction: the console role cannot read chain_assets.
// ponytail: newest 100 open incidents; page it if an incident storm ever outgrows that.
export const OPEN_INCIDENTS_SQL = `
  SELECT i.id,
         i.blockchain_id,
         chain.name           AS chain_name,
         chain.network,
         i.wallet_id,
         i.chain_asset_id,
         i.chain_transaction_id,
         tx.tx_hash,
         (SELECT movement.symbol
            FROM public.wallet_transactions AS movement
           WHERE movement.wallet_id = i.wallet_id
             AND movement.chain_asset_id = i.chain_asset_id
             AND movement.chain_transaction_id = i.chain_transaction_id
           LIMIT 1)           AS symbol,
         i.amount::text       AS amount,
         i.kind,
         i.detected_at
    FROM public.treasury_incidents AS i
    JOIN public.blockchains AS chain ON chain.id = i.blockchain_id
    JOIN public.chain_transactions AS tx ON tx.id = i.chain_transaction_id
   WHERE i.acknowledged_at IS NULL
     AND ($1::uuid IS NULL OR i.blockchain_id = $1::uuid)
   ORDER BY i.detected_at DESC, i.id
   LIMIT 100
`;

const ACKNOWLEDGE_SQL = `
  UPDATE public.treasury_incidents
     SET acknowledged_at = clock_timestamp(),
         acknowledged_by = $2,
         acknowledgement_reason = $3
   WHERE id = $1
     AND acknowledged_at IS NULL
  RETURNING id, acknowledged_at, acknowledged_by, acknowledgement_reason
`;

const REASON_LIMIT = 200;

/**
 * The backend's reason rule (ops' printableText): trimmed, 1 to 200 characters (code points, not UTF-16 units), each a
 * letter, mark, number, punctuation, symbol or space (no control or format character such as a bidi override, no line
 * or paragraph separator, nothing unassigned, no lone surrogate), and at least one a reader can see; else null.
 */
export function acknowledgementReason(value: unknown): string | null {
  const reason = typeof value === "string" ? value.trim() : "";
  return reason !== "" && [...reason].length <= REASON_LIMIT && readableText(reason) ? reason : null;
}

function treasuryIncidentAudit(
  adminUser: IAdminUserExpressRequest["adminUser"],
  incidentId: string,
  reason: string,
) {
  return {
    adminUser: adminUser as never,
    action: "treasury_incidents.acknowledge",
    targetType: "treasury_incident",
    targetId: incidentId,
    after: { acknowledgement_reason: reason },
  };
}

export function initTreasuryIncidentsApi(app: express.Application, admin: AdminForth) {
  const client = () => admin.resource("wallets").dataConnector.client;
  const auditEvents = () => admin.resource("audit_events") as unknown as ConsoleAuditSink;
  const request = (req: IAdminUserExpressRequest) => req as unknown as express.Request;
  // DB errors can name columns and roles: log the cause, answer with a state.
  const unavailable = (res: express.Response, error: unknown) => {
    console.error(`treasury incidents query failed: ${error instanceof Error ? error.message : String(error)}`);
    res.status(503).json({ error: "Treasury incidents are unavailable" });
  };

  app.get(
    `${CONSOLE_API_BASE}/treasury-incidents`,
    admin.express.authorize(
      requireAction("custom:balances.read", async (req, res) => {
        const networkId = request(req).query.network_id;
        if (networkId !== undefined && !isUuid(networkId)) {
          res.status(400).json({ error: "Not a network id" });
          return;
        }
        res.setHeader("Cache-Control", "no-store");
        try {
          const { rows } = await client().query(OPEN_INCIDENTS_SQL, [networkId ?? null]);
          res.json({ incidents: rows });
        } catch (error: unknown) {
          unavailable(res, error);
        }
      }),
    ),
  );

  // Audit first, as at every console door; the WHERE lets only an open incident be acknowledged.
  app.post(
    `${CONSOLE_API_BASE}/treasury-incidents/:id/acknowledge`,
    admin.express.authorize(
      requireAction("custom:treasury_incidents.acknowledge", async (req, res) => {
        const id = request(req).params.id;
        if (!isUuid(id)) {
          res.status(400).json({ error: "Not an incident id" });
          return;
        }
        const reason = acknowledgementReason(request(req).body?.reason);
        if (reason === null) {
          res.status(400).json({ error: `A reason is required: 1 to ${REASON_LIMIT} printable characters` });
          return;
        }
        const recorded = await guardWithAudit(auditEvents(), treasuryIncidentAudit(req.adminUser, id, reason));
        if (!recorded.ok) {
          res.status(503).json({ error: recorded.error });
          return;
        }
        try {
          const { rows } = await client().query(ACKNOWLEDGE_SQL, [id, actorOf(req.adminUser as never), reason]);
          if (rows.length === 0) {
            res.status(409).json({ error: "This incident is already acknowledged, or does not exist" });
            return;
          }
          res.json({ incident: rows[0] });
        } catch (error: unknown) {
          unavailable(res, error);
        }
      }),
    ),
  );
}
