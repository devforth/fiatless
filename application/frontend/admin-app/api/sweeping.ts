import AdminForth, { Filters } from "adminforth";

const FIATLESS_BASE_URL = process.env.FIATLESS_BASE_URL || "http://localhost:8080";

// Numeric EVM chain ids for the seeded chains. Dynamically-added EVM chains carry
// their id in the chain code ("evm-<id>"); see classify(). Tron needs no numeric id.
const EVM_CHAIN_IDS: Record<string, Record<string, number>> = {
  ethereum: { MAINNET: 1, SEPOLIA: 11155111 },
  bsc: { MAINNET: 56, TESTNET: 97 },
};

type ChainKind = "tron" | "evm";

// classify decides whether a blockchain supports sweeping and, for EVM, resolves
// the numeric chain id the Go router is keyed by. Returns null for chains without
// sweeping support (bitcoin / solana / xrpl) or an unresolvable EVM id.
function classify(
  chainCode: string,
  network: string,
): { kind: ChainKind; evmChainId: number | null } | null {
  if (chainCode === "tron") return { kind: "tron", evmChainId: null };
  if (chainCode === "ethereum" || chainCode === "bsc") {
    const id = EVM_CHAIN_IDS[chainCode]?.[network];
    return id ? { kind: "evm", evmChainId: id } : null;
  }
  const dynamic = /^evm-(\d+)$/.exec(chainCode);
  if (dynamic) return { kind: "evm", evmChainId: Number(dynamic[1]) };
  return null;
}

// Mirror IdentityCell.vue / sweepingFlow.ts: turn a relative logo path into an
// absolute URL against the backend.
function absoluteLogo(rawUrl: unknown): string {
  if (!rawUrl) return "";
  const url = String(rawUrl);
  if (/^(https?:)?\/\//i.test(url) || /^(data|blob):/i.test(url)) return url;
  return `${FIATLESS_BASE_URL.replace(/\/$/, "")}/${url.replace(/^\//, "")}`;
}

export function initSweepingApi(admin: AdminForth) {
  // Lists the blockchains that support sweeping, each with its selectable tokens.
  // Available to any authenticated admin (read-only); starting a sweep is gated
  // separately in /start_sweeping.
  admin.express.endpoint({
    method: "GET",
    path: "/sweeping_options",
    handler: async () => {
      const [chains, blockchains] = await Promise.all([
        admin.resource("chains").list([], 1000),
        admin.resource("blockchains").list([], 1000),
      ]);
      const codeByChainId = new Map<string, string>(
        chains.map((c: any) => [c.id, c.code]),
      );

      const options = [];
      for (const bc of blockchains) {
        const cls = classify(codeByChainId.get(bc.chain_id) ?? "", bc.network);
        if (!cls) continue;

        const tokens = await admin
          .resource("tokens")
          .list([Filters.EQ("blockchain_id", bc.id)], 1000);
        // Safety net: a sweepable chain should always have at least its native
        // token, but never offer one with no tokens to pick.
        if (!tokens.length) continue;

        options.push({
          id: bc.id,
          name: bc.name,
          network: bc.network,
          kind: cls.kind,
          evmChainId: cls.evmChainId,
          logoUrl: absoluteLogo(bc.logo_url),
          tokens: tokens.map((t: any) => ({
            id: t.id,
            symbol: t.symbol,
            name: t.name,
            decimals: t.decimals,
            contractAddress: t.contract_address ?? null,
            isNative: !t.contract_address,
            logoUrl: absoluteLogo(t.logo_url),
          })),
        });
      }

      return { blockchains: options };
    },
  });

  // Starts a sweeping session by proxying to the Go backend's per-chain endpoint.
  // Superadmin-only. The chain kind / numeric id are re-resolved server-side from
  // the blockchain record — never trusted from the client.
  admin.express.endpoint({
    method: "POST",
    path: "/start_sweeping",
    handler: async ({ body, adminUser, response }) => {
      if (adminUser?.dbUser?.role !== "superadmin") {
        response.setStatus(403);
        return { error: "Only superadmins can start a sweeping session" };
      }

      const { blockchainId, tokenId, minAmount, targetWallet } = body ?? {};
      if (!blockchainId || !tokenId) {
        response.setStatus(400);
        return { error: "blockchainId and tokenId are required" };
      }
      const min = Number(minAmount);
      if (!Number.isFinite(min) || min <= 0) {
        response.setStatus(400);
        return { error: "min_amount must be a positive number" };
      }

      const blockchain = await admin
        .resource("blockchains")
        .get([Filters.EQ("id", blockchainId)]);
      if (!blockchain) {
        response.setStatus(404);
        return { error: "Blockchain not found" };
      }
      const chain = await admin
        .resource("chains")
        .get([Filters.EQ("id", blockchain.chain_id)]);
      const cls = classify(chain?.code ?? "", blockchain.network);
      if (!cls) {
        response.setStatus(400);
        return { error: "This blockchain does not support sweeping" };
      }

      const token = await admin.resource("tokens").get([Filters.EQ("id", tokenId)]);
      if (!token || token.blockchain_id !== blockchainId) {
        response.setStatus(400);
        return { error: "Token does not belong to the selected blockchain" };
      }

      // min_amount is sent as a string so the backend's decimal parser keeps full
      // precision; target_wallet is optional (backend defaults to the main wallet).
      const payload: Record<string, string> = {
        token_id: tokenId,
        min_amount: String(minAmount),
      };
      if (targetWallet) payload.target_wallet = String(targetWallet).trim();

      const url =
        cls.kind === "tron"
          ? `${FIATLESS_BASE_URL}/api/v1/tron/start-sweeping`
          : `${FIATLESS_BASE_URL}/api/v1/ethereum/${cls.evmChainId}/start-sweeping`;

      let res: Response;
      try {
        res = await fetch(url, {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(payload),
        });
      } catch (e: any) {
        response.setStatus(502);
        return { error: `Could not reach backend: ${e?.message ?? e}` };
      }

      const text = await res.text();
      if (!res.ok) {
        response.setStatus(res.status);
        return { error: text || `Backend returned ${res.status}` };
      }

      let data: any = {};
      try {
        data = text ? JSON.parse(text) : {};
      } catch {
        // non-JSON success body — fall through with a null session id
      }
      return { sessionId: data.session_id ?? null };
    },
  });
}
