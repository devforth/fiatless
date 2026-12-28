import express from "express";
import AdminForth from "adminforth";
import {
  HELD_FILTERS,
  HELD_PAGE,
  heldAnswerAudit,
  parseHeldAnswer,
  toHeldAnswerRequest,
  type HeldPage,
} from "../../custom/shared/heldPayments.js";
import { explorerTxUrl } from "../../custom/shared/explorerLink.js";
import { sessionCan } from "../permissions.js";
import { reasonOf } from "../logSafe.js";
import { isUuid } from "./fiatless.js";
import { answerHeldPayment, send } from "./publicApi.js";
import { refused, route, type Parsed } from "./route.js";

// Newest first, each status by idx_payment_holds_listing; the names are read for one page alone.
export const HELD_PAYMENTS_SQL = `
  SELECT hold.id, hold.status, hold.reason, hold.restored, hold.amount::text AS amount, hold.destination_address, hold.destination_tag,
         hold.created_at, hold.created_at::text AS position, payment.state = 'confirmed' AS confirmed, payment.tx_hash,
         deposit.external_id AS customer, asset.symbol, coin.standard = 'native' AS native, chain.name AS chain_name,
         chain.network,
         chain.explorer_url, family.code AS chain_code
    FROM unnest($1::text[]) AS wanted (status)
   CROSS JOIN LATERAL (
         SELECT * FROM public.payment_holds AS held
          WHERE held.status = wanted.status AND (held.created_at, held.id) < ($2::timestamptz, $3::uuid)
          ORDER BY held.created_at DESC, held.id DESC
          LIMIT 11) AS hold
    JOIN public.chain_transactions AS payment ON payment.id = hold.chain_transaction_id
    JOIN public.deposit_wallets AS deposit ON deposit.id = hold.deposit_wallet_id
    JOIN public.chain_asset_symbols AS asset ON asset.chain_asset_id = hold.chain_asset_id
    JOIN public.chain_asset_deployments AS coin ON coin.chain_asset_id = hold.chain_asset_id
    JOIN public.blockchains AS chain ON chain.id = hold.blockchain_id
    JOIN public.chains AS family ON family.id = chain.chain_id
   ORDER BY hold.created_at DESC, hold.id DESC
   LIMIT 11
`;

const START = ["infinity", "ffffffff-ffff-ffff-ffff-ffffffffffff"];
const POSITION = /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d{1,6})?[+-]\d{2}(?::\d{2})?$/;

type Asked = { statuses: string[]; after: string[] };

// The browser's query, read name by name; a cursor is the last row's own place.
export function heldPaymentsRequest(query: unknown): Parsed<Asked> {
  const { filter = "all", cursor = "" } = (query ?? {}) as Record<string, unknown>;
  const statuses = HELD_FILTERS.find((known) => known.id === filter)?.statuses;
  const after = cursor === "" ? START : String(cursor).split("_");
  if (!statuses || after.length !== 2 || (cursor !== "" && !(POSITION.test(after[0]) && isUuid(after[1])))) {
    return refused("Not a held payments filter or cursor");
  }
  return { ok: true, value: { statuses, after } };
}

export function initHeldPaymentsApi(app: express.Application, admin: AdminForth) {
  route(app, admin, {
    method: "get",
    path: "/held-payments",
    key: "withdrawals:list",
    parse: (req) => heldPaymentsRequest(req.query),
    handle: async ({ req, res, value }) => {
      const seesAddress = sessionCan(req.adminUser, "field:withdrawals.destination_address");
      const seesTag = sessionCan(req.adminUser, "field:withdrawals.destination_tag");
      try {
        const client = admin.resource("wallets").dataConnector.client;
        const { rows } = await client.query(HELD_PAYMENTS_SQL, [value.statuses, ...value.after]);
        const page: HeldPage = {
          rows: rows.slice(0, HELD_PAGE).map((row: Record<string, unknown>) => ({
            id: String(row.id),
            status: String(row.status),
            reason: row.reason === null ? null : String(row.reason),
            restored: row.restored === true,
            amount: String(row.amount),
            symbol: String(row.symbol),
            native: row.native === true,
            customer: String(row.customer ?? ""),
            network: String(row.chain_name),
            network_kind: String(row.network),
            chain: String(row.chain_code),
            at: new Date(row.created_at as string).toISOString(),
            confirmed: row.confirmed === true,
            tx_hash: String(row.tx_hash),
            tx_url: explorerTxUrl(row.explorer_url, row.tx_hash),
            // A tag the role may not read withholds the address too: nobody approves a destination in part.
            destination:
              seesAddress && row.destination_address !== null && (row.destination_tag === null || seesTag)
                ? {
                    address: String(row.destination_address),
                    tag: row.destination_tag === null ? null : Number(row.destination_tag),
                  }
                : null,
          })),
          next: rows.length > HELD_PAGE ? `${rows[HELD_PAGE - 1].position}_${rows[HELD_PAGE - 1].id}` : null,
        };
        res.json(page);
      } catch (error: unknown) {
        console.error(`held payments failed: ${reasonOf(error)}`);
        res.status(503).json({ error: "Held payments could not be read" });
      }
    },
  });

  // Sending moves the money and asks a fresh code; a release lets it be swept to the treasury and asks none.
  for (const sends of [false, true]) {
    route(app, admin, {
      method: "post",
      path: `/held-payments/:id/${sends ? "send" : "release"}`,
      key: "custom:withdrawals.approve",
      parse: (req) => parseHeldAnswer(req.params?.id, sends, req.body),
      stepUp: sends,
      audit: (answer) => ({
        action: sends ? "held_payments.send" : "held_payments.release",
        targetType: "payment_hold",
        targetId: answer.id,
        after: heldAnswerAudit(answer),
      }),
      handle: async ({ res, value, auditEventId }) =>
        send(res, await answerHeldPayment(value.id, toHeldAnswerRequest(value, auditEventId))),
    });
  }
}
