<template>
  <!-- The injected area defaults to a dim text colour in dark mode, so the panel names its own. Each asset is a row with
       its share of the wallet's value, opening its transactions; the rows are the share, as no pie can be a link. -->
  <section
    class="mt-6 rounded-lg border border-consoleLine bg-consoleSurface p-5 text-consoleText"
    aria-labelledby="wallet-balances-heading"
  >
    <LiveUpdates :topics="['balances', 'prices']" @change="reload" />
    <div class="mb-3 flex flex-wrap items-baseline justify-between gap-x-3">
      <h2 id="wallet-balances-heading" class="text-lg font-semibold text-consoleText">Balances</h2>
      <p
        v-if="!loading && !error && balances.length"
        class="tabular-nums text-xl font-semibold"
        :title="totalUsd.exact"
      >
        <span v-if="valuation.segments.length || !valuation.unvalued.length">
          <span v-if="totalUsd.truncated">≈ </span>{{ totalUsd.text }}
          <span class="ml-1 text-[13px] font-normal text-consoleTextDim">USD</span>
        </span>
        <span v-else class="text-base font-medium text-consoleTextDim">Unknown</span>
      </p>
    </div>
    <p v-if="unvaluedNote" class="mb-1 text-sm leading-6 text-consoleWarning">{{ unvaluedNote }}</p>
    <p v-if="provisionalNote" class="mb-1 text-sm leading-6 text-consoleWarning">{{ provisionalNote }}</p>

    <div v-if="loading" class="space-y-3" aria-busy="true">
      <div v-for="n in 2" :key="n" class="flex items-center gap-3">
        <Skeleton type="avatar" class="h-9 w-9" />
        <Skeleton type="input" class="h-9 flex-1" />
      </div>
    </div>

    <p
      v-else-if="error"
      class="rounded border border-pillNegativeEdge bg-pillNegativeFill px-3 py-2 text-sm text-consoleNegative"
      role="alert"
    >
      {{ error }}
    </p>

    <p v-else-if="!balances.length" class="text-sm text-consoleTextDim">No balances yet.</p>

    <ul v-else class="divide-y divide-consoleLine">
      <li
        v-for="row in valuation.rows"
        :key="`${row.asset.chain_asset_id || row.asset.symbol}-${row.asset.asset_key}`"
        class="grid grid-cols-[36px_minmax(0,1fr)] gap-x-3 gap-y-2 py-4 sm:grid-cols-[36px_minmax(0,1fr)_minmax(120px,200px)_minmax(160px,auto)] sm:items-center"
      >
        <img
          v-if="logoOf(row.asset)"
          :src="logoOf(row.asset)"
          :alt="`${row.asset.symbol} logo`"
          class="h-9 w-9 shrink-0 object-contain"
        />
        <div
          v-else
          class="flex h-9 w-9 shrink-0 items-center justify-center rounded-full bg-consoleRaised text-sm font-semibold text-consoleTextDim ring-1 ring-consoleLine"
          aria-hidden="true"
        >
          {{ initialOf(row.asset) }}
        </div>

        <div class="min-w-0 flex-1">
          <div class="flex flex-wrap items-baseline gap-x-2 gap-y-1">
            <span class="break-words font-medium text-consoleText">{{ row.asset.symbol }}</span>
            <span class="break-words text-sm text-consoleTextDim">{{ row.asset.asset_name }}</span>
          </div>
          <div class="mt-1 break-words text-[13px] leading-6 text-consoleTextDim">
            <a
              v-if="transactionsHref(row.asset)"
              :href="transactionsHref(row.asset)"
              class="text-consoleLink underline decoration-dotted underline-offset-2 hover:decoration-solid"
              >{{ transactionLabel(row.asset) }}</a
            >
            <template v-else>{{ transactionLabel(row.asset) }}</template>
            <template v-if="activityAt(row.asset)">
              <span aria-hidden="true"> · </span><span title="Last activity">{{ activityAt(row.asset) }}</span>
            </template>
          </div>
        </div>

        <div class="col-start-2 flex min-w-0 items-center gap-3 sm:col-start-3">
          <template v-if="row.usd !== null && row.share > 0">
            <span class="wallet-share" aria-hidden="true"
              ><span class="wallet-share-bar" :style="{ width: percent(row) }"></span
            ></span>
            <span class="w-14 flex-none text-right text-sm tabular-nums"
              >{{ percent(row) }}<span class="sr-only"> of the wallet's value</span></span
            >
          </template>
        </div>

        <div class="col-start-2 min-w-0 text-left sm:col-start-4 sm:text-right">
          <div
            class="break-words font-mono text-lg font-semibold tabular-nums text-consoleText"
            :title="confirmed(row.asset).exact"
          >
            {{ confirmed(row.asset).text }}<span v-if="confirmed(row.asset).truncated" aria-hidden="true">…</span>
            <span class="ml-1 text-[13px] font-normal text-consoleTextDim">{{ row.asset.symbol }}</span>
          </div>
          <!-- The caveat travels with the figure: a row read on its own must not look corroborated. -->
          <div
            class="mt-1 flex flex-wrap items-center justify-start gap-1.5 text-sm tabular-nums text-consoleText sm:justify-end"
          >
            <template v-if="row.usd !== null">
              <span :title="usdOf(row).exact"><span v-if="usdOf(row).truncated">≈ </span>{{ usdOf(row).text }}</span>
              <span class="text-[13px] font-normal text-consoleTextDim">USD</span>
              <InfoTip v-if="row.provisional" :text="`Provisional rate: ${row.reason}`" />
            </template>
            <template v-else>
              <span class="text-consoleTextDim">Not valued</span><InfoTip :text="String(row.reason)" />
            </template>
          </div>
          <div
            v-if="hasPending(row.asset)"
            class="mt-1 break-words text-[13px] font-medium tabular-nums text-consoleWarning"
            :title="pending(row.asset).exact"
          >
            {{ pending(row.asset).text }}<span v-if="pending(row.asset).truncated" aria-hidden="true">…</span> pending
          </div>
        </div>
      </li>
    </ul>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { Skeleton } from "@/afcl";
import { callAdminForthApi } from "@/utils";

import InfoTip from "./InfoTip.vue";
import LiveUpdates from "./LiveUpdates.vue";
import { useCoreStore } from "@/stores/core";
import { can } from "../shared/can";
import { chainLogoSrc } from "../shared/chainLogo";
import { formatConsoleDateTime } from "../shared/consoleDate";
import { walletTransactionsHref } from "../shared/consoleUrl";
import { formatAssetAmount, isNonZeroExactDecimal, USD_DECIMALS } from "../shared/exactDecimal";
import type { Rate, RatesResponse } from "../shared/rates";
import { consoleGet, consoleReply, errorMessageOf } from "../shared/api";
import { type AssetBalance, type AssetValue, valueWallet } from "../lib/walletValuation";

const props = defineProps<{
  record: Record<string, any>;
  resource?: unknown;
  adminUser?: unknown;
  meta?: unknown;
}>();

const core = useCoreStore();
const balances = ref<AssetBalance[]>([]);
const loading = ref(true);
const error = ref("");
// Each asset's movements as the Transactions list counts them, read from the list itself: a row's count is the
// list it opens. Unread (no key, or a failed read), the balance's own count shows, and no link.
const listed = ref<Record<string, number>>({});

const logoOf = (asset: AssetBalance) => chainLogoSrc(asset.logo_url);
const initialOf = (asset: AssetBalance) =>
  String(asset.symbol || "?")
    .charAt(0)
    .toUpperCase();
// Every digit, even for XRPL assets with null decimals: the input's own length always covers its fraction.
const confirmed = (asset: AssetBalance) =>
  formatAssetAmount(asset.confirmed_amount, String(asset.confirmed_amount).length);
const pending = (asset: AssetBalance) => formatAssetAmount(asset.pending_amount, String(asset.pending_amount).length);
const hasPending = (asset: AssetBalance) => isNonZeroExactDecimal(asset.pending_amount);
const activityAt = (asset: AssetBalance) => formatConsoleDateTime(asset.last_activity_at);
const countOf = (asset: AssetBalance) =>
  asset.chain_asset_id && asset.chain_asset_id in listed.value
    ? listed.value[asset.chain_asset_id]
    : Number(asset.transaction_count);
const transactionLabel = (asset: AssetBalance) =>
  `${countOf(asset)} ${countOf(asset) === 1 ? "transaction" : "transactions"}`;
// No chain_asset_id, no link: an unfiltered link would open every wallet's history; nor one to an empty list.
const transactionsHref = (asset: AssetBalance) =>
  asset.chain_asset_id && listed.value[asset.chain_asset_id] > 0
    ? walletTransactionsHref(String(props.record?.id), asset.chain_asset_id)
    : "";

// null = the rates request failed ("unreachable"); [] = the service is up but prices nothing ("unrated").
const rates = ref<Rate[] | null>(null);
const now = ref(Date.now());

const valuation = computed(() => valueWallet(balances.value, rates.value, now.value));
const totalUsd = computed(() => formatAssetAmount(valuation.value.total, USD_DECIMALS));
const usdOf = (row: AssetValue) => formatAssetAmount(row.usd, USD_DECIMALS);
const percent = (row: AssetValue) => `${(row.share * 100).toFixed(1)}%`;

const unvaluedNote = computed(() => {
  const missing = valuation.value.unvalued.length;
  const total = valuation.value.rows.length;
  return missing ? `${missing} of ${total} ${total === 1 ? "asset" : "assets"} not valued.` : "";
});

const provisionalNote = computed(() => {
  const names = valuation.value.provisional.map((row) => row.asset.symbol).join(", ");
  return names ? `${names}: provisional rate.` : "";
});

// One list read per asset, a row at most: its total is the count.
async function loadCounts(walletId: string) {
  if (!can(core.adminUser, "wallet_transactions:list")) return;
  const counted: Record<string, number> = {};
  await Promise.all(
    balances.value
      .map((asset) => asset.chain_asset_id)
      .filter((asset): asset is string => typeof asset === "string" && asset !== "")
      .map(async (asset) => {
        const answer = await callAdminForthApi({
          path: "/get_resource_data",
          method: "POST",
          body: {
            resourceId: "wallet_transactions",
            source: "list",
            limit: 1,
            offset: 0,
            sort: [],
            filters: [
              { field: "wallet_id", operator: "eq", value: walletId },
              { field: "chain_asset_id", operator: "eq", value: asset },
            ],
          },
        }).catch(() => null);
        if (answer && !answer.error && typeof answer.total === "number") counted[asset] = answer.total;
      }),
  );
  listed.value = counted;
}

async function loadBalances(walletId: string) {
  // After the first read, a failed one keeps the last on screen.
  const fail = (message: string) => {
    if (loading.value) error.value = message;
  };
  try {
    const reply = await consoleReply("GET", `/wallets/${encodeURIComponent(walletId)}/balances`);
    if (!reply.ok) {
      // A failed read must not look like an empty wallet.
      fail(errorMessageOf(reply.body, reply.status));
      return;
    }
    const listed = (reply.body as { balances?: unknown } | null)?.balances;
    balances.value = Array.isArray(listed) ? listed : [];
    error.value = "";
  } catch {
    fail("Could not load balances.");
  } finally {
    loading.value = false;
  }
}

// A rates failure only degrades USD to "Unknown": the balances are still true.
async function loadRates() {
  try {
    const body = await consoleGet<RatesResponse>("/rates");
    if (!Array.isArray(body?.data) || body.quote_currency !== "USD") throw new Error("rates");
    rates.value = body.data;
  } catch {
    // Never read stays null ("unreachable"); a read snapshot stands until its own expiry, which the clock enforces.
  } finally {
    now.value = Date.now();
  }
}

let reading = false;
let again = false;
async function reload() {
  const walletId = props.record?.id;
  if (!walletId) return;
  // A change during a read may have missed it: read once more after.
  if (reading) {
    again = true;
    return;
  }
  reading = true;
  await Promise.all([loadBalances(String(walletId)), loadRates()]);
  await loadCounts(String(walletId));
  reading = false;
  if (again) {
    again = false;
    void reload();
  }
}

// References expire in minutes; an open page must not keep valuing at a stale snapshot.
let clock: ReturnType<typeof setInterval>;

onMounted(() => {
  if (!props.record?.id) {
    loading.value = false;
    error.value = "This record has no wallet id.";
    return;
  }
  void reload();
  clock = setInterval(() => {
    now.value = Date.now();
  }, 60000);
});

onBeforeUnmount(() => {
  clearInterval(clock);
});
</script>

<style scoped>
/* A share of the wallet's value: a neutral bar, its percent beside it. */
.wallet-share {
  display: block;
  flex: 1 1 0;
  min-width: 0;
  height: 8px;
  border-radius: 4px;
  background: #1c242d;
}
.wallet-share-bar {
  display: block;
  height: 100%;
  border-radius: 4px;
  background: #9aa7b4;
}
</style>
