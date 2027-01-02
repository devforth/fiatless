import express from "express";
import AdminForth, { type IAdminUserExpressRequest } from "adminforth";
import { networkTitle } from "../../custom/shared/chainHue.js";
import type { AdminRuntimeMode } from "../runtimeAdmission.js";
import {
  destinationTypeFor,
  FEE_POLICIES,
  ownAddressOf,
  parseWithdrawalSubmission,
  takesFeePolicy,
  usesDestinationTag,
  validateAddress,
  validateAmount,
  type AssetOption,
  type WithdrawalSubmission,
} from "../../custom/shared/withdrawalForm.js";
import { isUuid } from "./fiatless.js";
import { refused, route } from "./route.js";
import { CATALOG_ASSETS_SQL, CATALOG_NETWORKS_SQL } from "./catalog.js";
import {
  createPayout,
  estimatePayoutFee,
  ownKey,
  payoutWaitingReason,
  runningAssets,
  send,
  type RunningAsset,
} from "./publicApi.js";
import { END_PAYOUT_DOOR, RELEASE_PAYOUT_DOOR } from "../../custom/shared/consoleDoors.js";
import { APPROVE_PAYOUT_DOOR } from "../../custom/shared/payoutApproval.js";
import { RECEIVE_KEY } from "../../custom/shared/treasuryReceive.js";
import { sessionCan } from "../permissions.js";
import { readShortfalls } from "./overview.js";
import { reasonOf } from "../logSafe.js";

// The withdrawal has no id yet: external_id joins this row to it.
export function withdrawalAudit(adminUser: IAdminUserExpressRequest["adminUser"], submission: WithdrawalSubmission) {
  return {
    adminUser: adminUser as never,
    action: "withdrawals.create",
    targetType: "withdrawal",
    targetId: submission.submission_id,
    after: {
      external_id: `console:${submission.submission_id}`,
      asset_id: submission.asset_id,
      amount: submission.amount,
      destination: { ...submission.destination },
      fee_policy: submission.fee_policy,
      reason: submission.reason,
    },
  };
}

type Row = Record<string, unknown>;

// New payout's choices: each asset the backend can pay out now, named by the console's own catalog rows. The family
// code that decides the XRPL tag and the floors comes from those rows, never from a public field.
export function payoutOptions(networks: Row[], assets: Row[], running: RunningAsset[]): AssetOption[] {
  const payable = new Set(running.filter((asset) => asset.withdraw).map((asset) => asset.id));
  const byId = new Map(networks.map((network) => [String(network.id), network]));
  const options: AssetOption[] = [];
  for (const asset of assets) {
    const network = byId.get(String(asset.network_id));
    if (!network || !payable.has(String(asset.id))) continue;
    const name = String(network.name);
    const chainCode = String(network.chain_code);
    const symbol = String(asset.symbol);
    options.push({
      value: String(asset.id),
      label: `${symbol} · ${name}`,
      symbol,
      coinCode: String(asset.coin_code),
      network: name,
      networkTitle: networkTitle(name, network.network),
      chain: name,
      networkId: String(network.id),
      chainCode,
      standard: String(asset.standard),
      decimals: typeof asset.decimals === "number" ? asset.decimals : null,
      usesTag: usesDestinationTag(chainCode),
      destinationType: destinationTypeFor(asset.standard),
      takesFeePolicy: takesFeePolicy(chainCode),
    });
  }
  return options.sort((a, b) => a.network.localeCompare(b.network) || a.symbol.localeCompare(b.symbol));
}

// Case folds on every family: a false warning costs a second look, a missed one a fake customer payment.
const OWN_ADDRESS_SQL = `
  SELECT lower(btrim(treasury.address)) = lower($2) AS treasury,
         (SELECT deposit.external_id FROM public.deposit_wallets AS deposit
           WHERE deposit.blockchain_id = $1 AND lower(deposit.address) = lower($2)
           ORDER BY deposit.created_at LIMIT 1) AS customer,
         chain.name AS chain_name, chain.network
    FROM public.blockchains AS chain
    LEFT JOIN public.wallet_meta AS meta ON meta.blockchain_id = chain.id
    LEFT JOIN public.wallets AS treasury ON treasury.meta_id = meta.id AND treasury.derivation_index = 0
   WHERE chain.id = $1
`;

// needs_operator: a case of it waits for a person (caseKinds.ts outgoing), or a lane set it or its case aside (Home's).
export const PAYOUT_SQL = `
  SELECT payout.blockchain_id, payout.chain_asset_id, payout.status,
         EXISTS (SELECT 1 FROM public.outbound_reconciliation_cases AS parked
                  WHERE parked.withdrawal_id = payout.id AND parked.status IN ('operator_attention'))
         OR EXISTS (SELECT 1 FROM public.lane_item_quarantine AS item
                      LEFT JOIN public.outbound_reconciliation_cases AS own ON own.id = item.item_id
                     WHERE item.quarantined_at IS NOT NULL
                       AND payout.id IN (item.item_id, own.withdrawal_id)) AS needs_operator
    FROM public.withdrawals AS payout
   WHERE payout.id = $1 AND payout.kind = 'payout'`;

// What holds this payout, as Send anyway, Reject and "It was not paid" read it: transfers that paid exactly it, and, with
// no chain_transaction_id, an earlier payout's transaction that may still arrive. The last two also refuse on what took
// its nonce and pays it. One row a transaction, its case first.
export const HELD_BY_SQL = `
  SELECT DISTINCT ON (held.tx_hash) held.incident_id, held.chain_transaction_id, held.tx_hash
    FROM (SELECT * FROM public.payout_held_by($1)
          UNION ALL
          SELECT NULL::uuid, taker.* FROM public.payout_paid_at_its_nonce($1) AS taker) AS held
   ORDER BY held.tx_hash, held.chain_transaction_id NULLS FIRST, held.incident_id`;

// The EVM transaction whose nonce holds a payout: its own, or, for a queued one ($2 its network, else null), the
// treasury's transaction sent before it, a gas top-up's too.
export const NONCE_GAP_SQL = `
  SELECT waiting.withdrawal_id, sent.kind, waiting.nonce::text AS nonce, waiting.empty_nonce::text AS empty_nonce,
         waiting.address AS treasury, waiting.fill_nonce::text AS fill_nonce, waiting.fill_status, waiting.fill_refusal_code
    FROM public.evm_waiting_nonces AS waiting
    JOIN public.withdrawals AS sent ON sent.id = waiting.withdrawal_id
   WHERE waiting.withdrawal_id = COALESCE((
         SELECT ahead.id FROM public.withdrawals AS ahead
          WHERE ahead.blockchain_id = $2::uuid AND ahead.kind <> 'sweep' AND ahead.status IN ('broadcast', 'confirming')
          LIMIT 1), $1::uuid)`;

export function initWithdrawalsApi(app: express.Application, admin: AdminForth, mode: AdminRuntimeMode) {
  const query = async (sql: string, params: unknown[] = []) =>
    (await admin.resource("wallets").dataConnector.client.query(sql, params)).rows as Row[];

  // A queued payout's own page says why it waits, as the merchant API reads it, and, as Home does, what its asset's
  // queue is short: unknown (null) without the balances key, and so is a reason the backend did not answer. Any payout's
  // page names the transfers that seem to have paid it, to whoever reads balances or decides on them, the nonce that holds
  // it, to whoever may fill it, and says whether it waits for an operator, to every role.
  route(app, admin, {
    method: "get",
    path: "/withdrawals/:id/shortfall",
    key: "withdrawals:show",
    parse: (req) => (isUuid(req.params?.id) ? { ok: true, value: req.params.id } : refused("Not a payout id")),
    handle: async ({ req, res, value: id }) => {
      const canTopUp = sessionCan(req.adminUser, RECEIVE_KEY);
      try {
        const [payout] = await query(PAYOUT_SQL, [id]);
        if (!payout) {
          res.status(404).json({ error: "No such payout" });
          return;
        }
        const waiting =
          payout.status !== "queued"
            ? null
            : await payoutWaitingReason(id).catch((error: unknown) => {
                console.error(`payout waiting reason failed: ${reasonOf(error)}`);
                return null;
              });
        const readsBalances = sessionCan(req.adminUser, "custom:balances.read");
        const decides = [END_PAYOUT_DOOR, APPROVE_PAYOUT_DOOR, RELEASE_PAYOUT_DOOR].some((key) =>
          sessionCan(req.adminUser, key),
        );
        const heldBy = readsBalances || decides ? await query(HELD_BY_SQL, [id]) : null;
        const [nonceGap = null] = sessionCan(req.adminUser, END_PAYOUT_DOOR)
          ? await query(NONCE_GAP_SQL, [id, payout.status === "queued" ? payout.blockchain_id : null])
          : [];
        const shortfalls = !readsBalances
          ? null
          : payout.status !== "queued"
            ? []
            : (await readShortfalls(query)).filter(
                (item) => item.network_id === payout.blockchain_id && item.asset_id === payout.chain_asset_id,
              );
        res.json({
          shortfalls,
          can_top_up: canTopUp,
          waiting_reason: waiting,
          needs_operator: payout.needs_operator === true,
          held_by: heldBy,
          nonce_gap: nonceGap,
        });
      } catch (error: unknown) {
        // DB and backend errors can name columns, roles and hosts: log the cause, answer with a state.
        console.error(`payout shortfall failed: ${reasonOf(error)}`);
        res.status(503).json({ error: "The payout's shortfall is unavailable" });
      }
    },
  });

  // Whether this console's own API key may create payouts, before a page offers a form the backend would refuse.
  route(app, admin, {
    method: "get",
    path: "/withdrawals/access",
    key: "custom:withdrawals.create",
    handle: async ({ res }) => send(res, await ownKey()),
  });

  route(app, admin, {
    method: "get",
    path: "/withdrawals/options",
    key: "custom:withdrawals.create",
    handle: async ({ res }) => {
      try {
        const mainnet = mode === "mainnet";
        const [networks, assets, running] = await Promise.all([
          query(CATALOG_NETWORKS_SQL, [mainnet]),
          query(CATALOG_ASSETS_SQL, [mainnet, null]),
          runningAssets(),
        ]);
        res.json({ assets: payoutOptions(networks, assets, running) });
      } catch (error: unknown) {
        // DB and backend errors can name columns, roles and hosts: log the cause, answer with a state.
        console.error(`payout options failed: ${reasonOf(error)}`);
        res.status(503).json({ error: "The assets a payout can use are unavailable" });
      }
    },
  });

  // The New payout form's fee line and whether the treasury can take the payout now, priced by the network's payout
  // lane as a dry run; the treasury's own figures only for a session that may read balances.
  route(app, admin, {
    method: "get",
    path: "/withdrawals/fee-estimate",
    key: "custom:withdrawals.create",
    parse: (req) => {
      const query = (req.query ?? {}) as Record<string, unknown>;
      const amount = validateAmount(query.amount);
      const address = validateAddress(query.address);
      const feePolicy = typeof query.fee_policy === "string" && query.fee_policy !== "" ? query.fee_policy : null;
      if (
        !isUuid(query.asset_id) ||
        !amount.ok ||
        !address.ok ||
        (feePolicy !== null && !(FEE_POLICIES as readonly string[]).includes(feePolicy))
      ) {
        return refused("An asset id, an address and an amount are required");
      }
      return {
        ok: true,
        value: { asset_id: query.asset_id, address: address.value, amount: amount.value, fee_policy: feePolicy },
      };
    },
    handle: async ({ req, res, value }) => {
      const answer = await estimatePayoutFee(value);
      if (answer.status === 200 && !sessionCan(req.adminUser, "custom:balances.read")) {
        answer.body = { ...answer.body, payable: null, has: null };
      }
      send(res, answer);
    },
  });

  // Only those who may create a payout learn whether an address is ours.
  route(app, admin, {
    method: "get",
    path: "/withdrawals/destination-check",
    key: "custom:withdrawals.create",
    parse: (req) => {
      const query = (req.query ?? {}) as Record<string, unknown>;
      const address = typeof query.address === "string" ? query.address.trim() : "";
      return !isUuid(query.network_id) || address === "" || address.length > 256
        ? refused("A network id and an address are required")
        : { ok: true, value: [query.network_id, address] };
    },
    handle: async ({ res, value }) => {
      try {
        res.json(ownAddressOf((await query(OWN_ADDRESS_SQL, value))[0]));
      } catch (error: unknown) {
        // DB errors can name columns and roles: log the cause, answer with a state.
        console.error(`destination check failed: ${reasonOf(error)}`);
        res.status(503).json({ error: "The destination check is unavailable" });
      }
    },
  });

  // The submission id is minted once in the dialog, so a retry sends the same external_id; minting here would pay twice.
  // So this route refuses a missing id instead of minting one, audits it first, and is the only caller of createPayout.
  route(app, admin, {
    method: "post",
    path: "/withdrawals",
    key: "custom:withdrawals.create",
    parse: (req) => parseWithdrawalSubmission(req.body),
    audit: (submission, req) => withdrawalAudit(req.adminUser, submission),
    // Not req.body: the backend refuses unknown fields such as submission_id and reason.
    handle: async ({ res, value }) => send(res, await createPayout(value)),
  });
}
