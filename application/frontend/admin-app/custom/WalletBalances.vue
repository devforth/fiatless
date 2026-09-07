<template>
  <div class="mt-4 rounded-lg border border-gray-200 bg-white p-4 dark:border-gray-700 dark:bg-gray-900">
    <div class="mb-3 flex items-baseline justify-between gap-3">
      <h3 class="text-base font-semibold text-gray-900 dark:text-gray-100">Balances</h3>
      <span
        v-if="balances.length"
        class="text-xs text-gray-500 dark:text-gray-400"
      >
        {{ balances.length }} {{ balances.length === 1 ? "asset" : "assets" }}
      </span>
    </div>

    <div v-if="loading" class="space-y-3" aria-busy="true">
      <div v-for="n in 2" :key="n" class="flex items-center gap-3">
        <Skeleton type="avatar" class="h-9 w-9" />
        <Skeleton type="input" class="h-9 flex-1" />
      </div>
    </div>

    <p
      v-else-if="error"
      class="rounded border border-red-300 bg-red-50 px-3 py-2 text-sm text-red-800 dark:border-red-700 dark:bg-red-900 dark:text-red-100"
      role="alert"
    >
      {{ error }}
    </p>

    <p v-else-if="!balances.length" class="text-sm text-gray-500 dark:text-gray-400">
      No balances yet — this wallet has never been credited on any chain.
    </p>

    <ul v-else class="divide-y divide-gray-100 dark:divide-gray-800">
      <li v-for="asset in balances" :key="`${asset.chain_asset_id || asset.symbol}-${asset.asset_key}`" class="flex items-center gap-3 py-3">
        <img
          v-if="logoOf(asset)"
          :src="logoOf(asset)"
          :alt="`${asset.symbol} logo`"
          class="h-9 w-9 shrink-0 object-contain"
        />
        <div
          v-else
          class="flex h-9 w-9 shrink-0 items-center justify-center rounded-full bg-gray-100 text-sm font-semibold text-gray-700 ring-1 ring-gray-200 dark:bg-gray-800 dark:text-gray-200 dark:ring-gray-700"
          aria-hidden="true"
        >
          {{ initialOf(asset) }}
        </div>

        <div class="min-w-0 flex-1">
          <div class="flex items-center gap-2">
            <span class="truncate font-medium text-gray-900 dark:text-gray-100">{{ asset.symbol }}</span>
            <span class="truncate text-sm text-gray-500 dark:text-gray-400">{{ asset.asset_name }}</span>
          </div>
          <div class="mt-0.5 truncate text-xs text-gray-400 dark:text-gray-500">
            {{ asset.standard }}
            <span aria-hidden="true"> · </span>
            <a
              v-if="transactionsHref(asset)"
              :href="transactionsHref(asset)"
              class="text-blue-700 underline decoration-dotted underline-offset-2 hover:decoration-solid dark:text-blue-400"
            >{{ transactionLabel(asset) }}</a>
            <template v-else>{{ transactionLabel(asset) }}</template>
            <template v-if="activityAt(asset)">
              <span aria-hidden="true"> · </span>last activity {{ activityAt(asset) }}
            </template>
          </div>
        </div>

        <div class="shrink-0 text-right">
          <div
            class="text-lg font-semibold tabular-nums text-gray-900 dark:text-gray-100"
            :title="confirmed(asset).exact"
          >
            {{ confirmed(asset).text }}<span v-if="confirmed(asset).truncated" aria-hidden="true">…</span>
            <span class="ml-1 text-xs font-normal text-gray-500 dark:text-gray-400">{{ asset.symbol }}</span>
          </div>
          <div
            v-if="hasPending(asset)"
            class="mt-0.5 text-xs font-medium tabular-nums text-amber-700 dark:text-amber-300"
            :title="pending(asset).exact"
          >
            {{ pending(asset).text }}<span v-if="pending(asset).truncated" aria-hidden="true">…</span> pending
          </div>
          <!-- A sum over a fragment of the ledger is not a balance. The marker
               travels with the figure so a row read on its own cannot pass for
               one. -->
          <div
            v-if="!asset.history_complete"
            class="mt-0.5 text-xs font-medium text-amber-700 dark:text-amber-300"
            data-history="partial"
          >
            partial — history {{ historyWord(asset) }}
          </div>
        </div>
      </li>
    </ul>

    <!-- Valued in USD. A section of this panel rather than a second injected
         component: it values exactly the rows fetched above, and two components
         fetching the same endpoint could disagree about what the wallet holds. -->
    <section v-if="!loading && !error && balances.length" class="wallet-usd mt-4 border-t border-gray-100 pt-4 dark:border-gray-800">
      <div class="flex flex-wrap items-baseline justify-between gap-x-3">
        <h4 class="text-sm font-semibold text-gray-900 dark:text-gray-100">Valued in USD</h4>
        <p class="tabular-nums text-xl font-semibold text-gray-900 dark:text-gray-100" :title="totalUsd.exact">
          <span v-if="valuation.segments.length || !valuation.unvalued.length">
            {{ totalUsd.text }}<span v-if="totalUsd.truncated" aria-hidden="true">…</span>
            <span class="ml-1 text-xs font-normal text-gray-500 dark:text-gray-400">USD</span>
          </span>
          <span v-else class="text-base font-medium text-gray-500 dark:text-gray-400">Unknown</span>
        </p>
      </div>

      <p class="mt-1 text-xs text-gray-500 dark:text-gray-400">
        Confirmed balances at market reference prices. These do not lock a payment price and do not
        change any crypto balance.
        <span v-if="unvaluedNote" class="text-amber-700 dark:text-amber-300">{{ unvaluedNote }}</span>
        <span v-if="partialNote" class="text-amber-700 dark:text-amber-300">{{ partialNote }}</span>
        <span v-if="provisionalNote" class="text-amber-700 dark:text-amber-300">{{ provisionalNote }}</span>
      </p>

      <!-- Only priced assets get a slice; an unvalued asset has no share to draw,
           and inventing one would put a guess on the screen. The reading of the
           chart is repeated as text below it, so the shares survive greyscale,
           a screen reader, and a chart that fails to draw at all. -->
      <div v-if="valuation.segments.length" ref="chartHost" class="mt-2" role="img" :aria-label="shareLabel">
        <PieChart :data="pieData" :options="pieOptions" />
      </div>

      <ul class="mt-3 space-y-1.5">
        <li
          v-for="row in valuation.rows"
          :key="`usd-${row.asset.chain_asset_id || row.asset.symbol}-${row.asset.asset_key}`"
          class="flex flex-wrap items-baseline gap-x-2 text-sm"
        >
          <span class="h-2.5 w-2.5 shrink-0 self-center rounded-sm" :style="{ background: hueOf(row) }" aria-hidden="true" />
          <span class="font-medium text-gray-900 dark:text-gray-100">{{ row.asset.symbol }}</span>
          <span class="tabular-nums text-xs text-gray-500 dark:text-gray-400" :title="confirmed(row.asset).exact">
            {{ confirmed(row.asset).text }}<span v-if="confirmed(row.asset).truncated" aria-hidden="true">…</span>
          </span>
          <span class="ml-auto tabular-nums" :title="row.usd || ''">
            <template v-if="row.usd !== null">
              <span class="text-gray-900 dark:text-gray-100">{{ usdOf(row).text }}<span v-if="usdOf(row).truncated" aria-hidden="true">…</span></span>
              <span class="ml-1 text-xs font-normal text-gray-500 dark:text-gray-400">USD</span>
              <!-- The caveat travels with the figure, not only in the caption:
                   a row read on its own must not look corroborated. -->
              <span v-if="row.provisional" class="ml-1 text-xs text-amber-700 dark:text-amber-300">({{ row.reason }})</span>
            </template>
            <template v-else>
              <span class="text-amber-700 dark:text-amber-300">Unknown</span>
              <span class="ml-1 text-xs text-gray-500 dark:text-gray-400">({{ row.reason }})</span>
            </template>
          </span>
          <span
            class="w-36 shrink-0 text-right tabular-nums text-xs text-gray-500 dark:text-gray-400"
            :title="row.price || ''"
          >
            <template v-if="row.price !== null">
              @ {{ rateOf(row).text }}<span v-if="rateOf(row).truncated" aria-hidden="true">…</span> USD
            </template>
          </span>
        </li>
      </ul>
    </section>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { PieChart, Skeleton } from "@/afcl";

import { chainLogoSrc } from "./chainLogo";
import { formatConsoleDateTime } from "./consoleDate";
import { walletTransactionsHref } from "./consoleUrl";
import { formatAssetAmount, isNonZeroExactDecimal, USD_DECIMALS } from "./exactDecimal";
import type { Rate, RatesResponse } from "./rates";
import { type AssetBalance, type AssetValue, valueWallet } from "./walletValuation";

const props = defineProps<{
  record: Record<string, any>;
  resource?: unknown;
  adminUser?: unknown;
  meta?: unknown;
}>();

const balances = ref<AssetBalance[]>([]);
const loading = ref(true);
const error = ref("");

const logoOf = (asset: AssetBalance) => chainLogoSrc(asset.logo_url);
const initialOf = (asset: AssetBalance) => String(asset.symbol || "?").charAt(0).toUpperCase();
const confirmed = (asset: AssetBalance) => formatAssetAmount(asset.confirmed_amount);
const pending = (asset: AssetBalance) => formatAssetAmount(asset.pending_amount);
const hasPending = (asset: AssetBalance) => isNonZeroExactDecimal(asset.pending_amount);
const activityAt = (asset: AssetBalance) => formatConsoleDateTime(asset.last_activity_at);
// The state behind an incomplete history: pending, running or failed for a
// wallet the lane tracks; "not tracked" for one it never enrolled.
const historyWord = (asset: AssetBalance) => asset.history_sync_status ?? "not tracked";
const transactionLabel = (asset: AssetBalance) =>
  `${asset.transaction_count} ${asset.transaction_count === "1" ? "transaction" : "transactions"}`;
// Without a chain_asset_id there is nothing to filter the list by, so the count
// stays plain text rather than becoming a link to every wallet's history.
const transactionsHref = (asset: AssetBalance) =>
  asset.chain_asset_id ? walletTransactionsHref(String(props.record?.id), asset.chain_asset_id) : "";

// null means the rates request failed or answered something that is not a rates
// snapshot. It is deliberately distinct from an empty list, which means the
// service is up and prices nothing: the panel says "unreachable" for the first
// and "unrated" for the second, and neither empties the balances above.
const rates = ref<Rate[] | null>(null);
const now = ref(Date.now());

const valuation = computed(() => valueWallet(balances.value, rates.value, now.value));
const totalUsd = computed(() => formatAssetAmount(valuation.value.total, USD_DECIMALS));
const usdOf = (row: AssetValue) => formatAssetAmount(row.usd, USD_DECIMALS);
const percent = (row: AssetValue) => `${(row.share * 100).toFixed(1)}%`;
// An unvalued asset gets the neutral, not a ninth hue: it is not a category of
// the total, it is the part of the wallet the total leaves out.
const hueOf = (row: AssetValue) =>
  row.usd === null ? "var(--wallet-usd-unknown)" : `var(--wallet-usd-${row.hue})`;
// The rate keeps a token headline's width, NOT the USD figure's two places: a
// stablecoin at 0.9999 and a rate of 0.00002 both round to nothing in cents,
// and a rate that reads as 1.00 or 0.00 is worse than no rate at all.
const rateOf = (row: AssetValue) => formatAssetAmount(row.price);

const unvaluedNote = computed(() => {
  const missing = valuation.value.unvalued.length;
  if (!missing) return "";
  const total = valuation.value.rows.length;
  return `${missing} of ${total} ${total === 1 ? "asset" : "assets"} could not be valued and ` +
    `${missing === 1 ? "is" : "are"} excluded from this total.`;
});

// A partial balance is among the unvalued, and the note above counts it; this
// names it and says why, because the remedy is a history walk, not a rate.
const partialNote = computed(() => {
  const count = valuation.value.partial.length;
  if (!count) return "";
  const names = valuation.value.partial.map((row) => row.asset.symbol).join(", ");
  return `${names} ${count === 1 ? "has" : "have"} an incomplete history: the amount is a ` +
    `fragment of the ledger and is excluded from this total.`;
});

// A provisional figure is in the total, so the total has to admit it. Said
// separately from the unvalued note: one is about what is missing, the other
// about how much to trust what is there.
const provisionalNote = computed(() => {
  const count = valuation.value.provisional.length;
  if (!count) return "";
  const names = valuation.value.provisional.map((row) => row.asset.symbol).join(", ");
  return `${names} ${count === 1 ? "rests" : "rest"} on a single recent source and ` +
    `${count === 1 ? "is" : "are"} not an eligible reference.`;
});

// The pie carries no axis, so its label is the whole reading of it.
const shareLabel = computed(() =>
  `Share of the valued total: ${valuation.value.segments
    .map((segment) => `${segment.asset.symbol} ${percent(segment)}`)
    .join(", ")}`,
);

/**
 * The chart takes concrete colours, so the palette is read back off the DOM
 * rather than duplicated here as a second list of hexes that could drift from
 * the validated one in this file's <style> block. `paletteEpoch` re-reads it
 * when AdminForth toggles the theme, which swaps every step.
 */
const chartHost = ref<HTMLElement | null>(null);
const paletteEpoch = ref(0);
let themeWatcher: MutationObserver | null = null;

const hueHex = (row: AssetValue) => {
  void paletteEpoch.value;
  const host = chartHost.value;
  const name = row.usd === null ? "--wallet-usd-unknown" : `--wallet-usd-${row.hue}`;
  const resolved = host ? getComputedStyle(host).getPropertyValue(name).trim() : "";
  // Before mount there is nothing to read. Apex would fall back to its own
  // palette, so hand it the neutral instead of a colour this panel never uses.
  return resolved || "#c3c2b7";
};

const pieData = computed(() =>
  valuation.value.segments.map((segment) => ({
    label: segment.asset.symbol,
    // Geometry only. The exact figure is in the tooltip and in the rows below,
    // and never passes through this number.
    amount: segment.share,
    color: hueHex(segment),
    usd: usdOf(segment).text,
    percent: percent(segment),
  })),
);

const pieOptions = computed(() => ({
  chart: { height: 240, type: "pie" as const },
  // AdminForth's base options switch on the donut centre labels and format the
  // value as `${value}k`. The values here are shares, so a single-asset wallet
  // rendered "1k" across the middle of its own pie — a number that is not a
  // quantity, not a price, and not true. There is no hole in a pie to put a
  // label in anyway.
  plotOptions: { pie: { donut: { labels: { show: false } } } },
  // Identity is never colour alone: the legend names every slice, and the rows
  // beneath repeat each share as a figure.
  legend: { position: "bottom" as const, labels: { colors: ["#9ca3af"] } },
  stroke: { width: 2, colors: ["transparent"] },
  tooltip: {
    y: {
      formatter: (_value: number, context: { seriesIndex: number }) => {
        const slice = pieData.value[context?.seriesIndex ?? -1];
        return slice ? `${slice.usd} USD · ${slice.percent}` : "";
      },
    },
  },
}));

async function loadBalances(walletId: string) {
  try {
    const response = await fetch(
      `/admin/api/wallets/${encodeURIComponent(walletId)}/balances`,
    );
    if (!response.ok) {
      // A failed read must not look like an empty wallet.
      const body = await response.json().catch(() => ({}));
      error.value = body?.error || `Could not load balances (${response.status}).`;
      return;
    }
    const body = await response.json();
    balances.value = Array.isArray(body?.balances) ? body.balances : [];
  } catch {
    error.value = "Could not load balances.";
  } finally {
    loading.value = false;
  }
}

// A rates failure degrades to "Unknown" and never surfaces as an error: the
// wallet's token balances are still true when the rate service is down, and
// blanking the panel over a missing USD figure would hide them.
async function loadRates() {
  try {
    const response = await fetch("/admin/api/rates", { cache: "no-store" });
    if (!response.ok) throw new Error("rates");
    const body: RatesResponse = await response.json();
    if (!Array.isArray(body?.data) || body.quote_currency !== "USD") throw new Error("rates");
    rates.value = body.data;
  } catch {
    rates.value = null;
  } finally {
    now.value = Date.now();
  }
}

// A reference expires in minutes, so a page left open would otherwise keep
// presenting an expired snapshot as a valuation.
let ratesTimer: ReturnType<typeof setInterval>;

onMounted(() => {
  const walletId = props.record?.id;
  if (!walletId) {
    loading.value = false;
    error.value = "This record has no wallet id.";
    return;
  }
  void loadBalances(String(walletId));
  void loadRates();
  ratesTimer = setInterval(() => void loadRates(), 60000);
  // AdminForth toggles the theme by putting `dark` on the root element, which
  // swaps every step of the palette. The swatches follow through CSS; the chart
  // holds resolved hexes and has to be told.
  themeWatcher = new MutationObserver(() => (paletteEpoch.value += 1));
  themeWatcher.observe(document.documentElement, { attributes: true, attributeFilter: ["class"] });
});

onBeforeUnmount(() => {
  clearInterval(ratesTimer);
  themeWatcher?.disconnect();
});
</script>

<style scoped>
/* Categorical hues for asset identity, in the fixed order walletValuation.ts
   assigns. Both modes are selected steps of the same eight hues, validated with
   the data-viz palette validator against this panel's own surfaces
   (#ffffff light, Tailwind gray-900 #111827 dark). Three light steps sit below
   3:1 against white, which is why every swatch is labelled with its symbol and
   every share is also printed as a figure in the rows below the bar. */
.wallet-usd {
  --wallet-usd-0: #2a78d6;
  --wallet-usd-1: #eb6834;
  --wallet-usd-2: #1baf7a;
  --wallet-usd-3: #eda100;
  --wallet-usd-4: #e87ba4;
  --wallet-usd-5: #008300;
  --wallet-usd-6: #4a3aa7;
  --wallet-usd-7: #e34948;
  --wallet-usd-unknown: #c3c2b7;
}
.dark .wallet-usd {
  --wallet-usd-0: #3987e5;
  --wallet-usd-1: #d95926;
  --wallet-usd-2: #199e70;
  --wallet-usd-3: #c98500;
  --wallet-usd-4: #d55181;
  --wallet-usd-5: #008300;
  --wallet-usd-6: #9085e9;
  --wallet-usd-7: #e66767;
  --wallet-usd-unknown: #52514e;
}
</style>
