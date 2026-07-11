import AdminForth, { Filters, Sorts } from "adminforth";

const FIATLESS_BASE_URL = process.env.FIATLESS_BASE_URL || "http://localhost:8080";

// Trim trailing zeros from a Postgres DECIMAL string (e.g. "1.500000000000000000" -> "1.5").
function fmtDec(value: unknown): string {
  if (value === null || value === undefined) return "0";
  let s = String(value);
  if (!s.includes(".")) return s;
  s = s.replace(/0+$/, "").replace(/\.$/, "");
  return s === "" || s === "-" ? "0" : s;
}

function absStr(value: unknown): string {
  const s = fmtDec(value);
  return s.startsWith("-") ? s.slice(1) : s;
}

function toNum(value: unknown): number {
  const n = parseFloat(String(value ?? "0"));
  return Number.isFinite(n) ? Math.abs(n) : 0;
}

// Mirror IdentityCell.vue: turn a relative logo path into an absolute URL.
function absoluteLogo(rawUrl: unknown): string {
  if (!rawUrl) return "";
  const url = String(rawUrl);
  if (/^(https?:)?\/\//i.test(url) || /^(data|blob):/i.test(url)) return url;
  return `${FIATLESS_BASE_URL.replace(/\/$/, "")}/${url.replace(/^\//, "")}`;
}

function buildExplorerUrl(template: unknown, txId: string): string | null {
  if (!template || !txId || txId.startsWith("failed:")) return null;
  const t = String(template);
  if (t.includes("{{tx_id}}")) return t.replace(/\{\{tx_id\}\}/g, txId);
  return `${t.replace(/\/$/, "")}/${txId}`;
}

// The target wallet is stored in the session Meta as {"target_wallet": "..."}.
// The connector may return it as a JSON string or an already-parsed object.
function parseTargetWallet(meta: unknown): string | null {
  if (!meta) return null;
  try {
    const m = typeof meta === "string" ? JSON.parse(meta) : meta;
    const target = (m as any)?.target_wallet;
    return typeof target === "string" && target ? target : null;
  } catch {
    return null;
  }
}

export function initSweepingFlowApi(admin: AdminForth) {
  admin.express.endpoint({
    method: "GET",
    path: "/sweeping_session_flow",
    handler: async ({ query }) => {
      const id = query?.id;
      if (!id) return { error: "Missing session id" };

      const session = await admin.resource("sweeping_sessions").get([Filters.EQ("id", id)]);
      if (!session) return { error: "Sweeping session not found" };

      const [token, sweeps] = await Promise.all([
        admin.resource("tokens").get([Filters.EQ("id", session.token_id)]),
        admin
          .resource("sweeps")
          .list([Filters.EQ("sweeping_session_id", id)], 5000, 0, Sorts.ASC("created_at")),
      ]);

      const [blockchain, walletMeta, derivedWalletCount] = await Promise.all([
        token?.blockchain_id
          ? admin.resource("blockchains").get([Filters.EQ("id", token.blockchain_id)])
          : Promise.resolve(null),
        session.wallet_meta_id
          ? admin.resource("wallet_meta").get([Filters.EQ("id", session.wallet_meta_id)])
          : Promise.resolve(null),
        session.wallet_meta_id
          ? admin.resource("wallets").count([Filters.EQ("meta_id", session.wallet_meta_id)])
          : Promise.resolve(0),
      ]);

      const mainWallet: string | null = walletMeta?.main_wallet ?? null;
      // Where this session consolidates funds: the configured target wallet
      // (stored in the session Meta) if present, else the main wallet.
      const targetWallet: string | null = parseTargetWallet(session.meta) || mainWallet;
      const explorerTemplate = blockchain?.explorer_url ?? null;

      // Fetch all linked transactions in one query, then index by id.
      const txIds = sweeps.map((s: any) => s.transaction_id).filter(Boolean);
      const transactions = txIds.length
        ? await admin.resource("transactions").list([Filters.IN("id", txIds)], 5000)
        : [];
      const txById = new Map<string, any>(transactions.map((t: any) => [t.id, t]));

      const distinctSources = new Set<string>();
      let sweptWeight = 0;
      let feesWeight = 0;
      let successCount = 0;
      let failedCount = 0;

      const flows = sweeps.map((sweep: any) => {
        const tx = txById.get(sweep.transaction_id) ?? {};
        const txId: string = tx.tx_id ?? "";
        const failed = Boolean(sweep.error_message) || txId.startsWith("failed:");
        const toAddress: string = tx.to_address ?? "";

        // to_address is the source wallet on Tron debits and on every failed
        // attempt; on EVM successes it is the destination (main) wallet, so the
        // source is not recorded on-chain capture.
        const isInflowToMain = !!mainWallet && toAddress === mainWallet;
        const sourceAddress = isInflowToMain ? null : toAddress || null;
        if (sourceAddress) distinctSources.add(sourceAddress);

        const amountNum = toNum(tx.amount);
        if (failed) {
          failedCount += 1;
        } else {
          successCount += 1;
          sweptWeight += amountNum;
          feesWeight += toNum(tx.fee);
        }

        return {
          transactionId: sweep.transaction_id,
          txId: txId.startsWith("failed:") ? null : txId,
          failed,
          errorMessage: sweep.error_message ?? null,
          amount: absStr(tx.amount),
          amountWeight: amountNum,
          fee: absStr(tx.fee),
          type: tx.type ?? null,
          createdAt: sweep.created_at ?? tx.created_at ?? null,
          sourceAddress,
          sourceKnown: !!sourceAddress,
          destinationAddress: targetWallet,
          explorerUrl: buildExplorerUrl(explorerTemplate, txId),
        };
      });

      return {
        session: {
          id: session.id,
          status: session.status ?? "UNKNOWN",
          minAmountThreshold: fmtDec(session.min_amount_threshold),
          createdAt: session.created_at ?? null,
          updatedAt: session.updated_at ?? null,
          mainWallet,
          targetWallet,
          token: token
            ? {
                symbol: token.symbol ?? "",
                name: token.name ?? "",
                logoUrl: absoluteLogo(token.logo_url),
                decimals: token.decimals ?? null,
                type: token.type ?? null,
                contractAddress: token.contract_address ?? null,
              }
            : null,
          blockchain: blockchain
            ? {
                name: blockchain.name ?? "",
                network: blockchain.network ?? "",
                symbol: blockchain.symbol ?? "",
                explorerUrl: explorerTemplate,
                logoUrl: absoluteLogo(blockchain.logo_url),
              }
            : null,
        },
        totals: {
          totalCount: flows.length,
          successCount,
          failedCount,
          sweptAmount: fmtDec(sweptWeight),
          sweptWeight,
          totalFees: fmtDec(feesWeight),
          distinctSources: distinctSources.size,
          derivedWalletCount,
        },
        flows,
      };
    },
  });
}
