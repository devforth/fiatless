<template>
  <!-- The show page's injected area inherits a dim default in dark mode; the
       panel names its own text colour so headings and cells read. -->
  <section class="wallet-usd mt-6 rounded-lg border border-consoleLine bg-consoleSurface p-5 text-consoleText" aria-labelledby="wallet-balances-heading">
    <div class="mb-3 flex items-baseline justify-between gap-3">
      <h2 id="wallet-balances-heading" class="text-lg font-semibold text-consoleText">Balances</h2>
      <span
        v-if="balances.length"
        class="text-sm text-consoleTextDim"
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
      class="rounded border border-pillNegativeEdge bg-pillNegativeFill px-3 py-2 text-sm text-consoleNegative"
      role="alert"
    >
      {{ error }}
    </p>

    <p v-else-if="!balances.length" class="text-sm text-consoleTextDim">
      No recorded balances for this wallet.
    </p>

    <!-- One row per balance, read off the valuation: `rows` is the balances in
         the endpoint's order, each with its USD figure, so the figure sits with
         the amount it values and no second list has to repeat the asset. -->
    <ul v-else class="divide-y divide-consoleLine">
      <li v-for="row in valuation.rows" :key="`${row.asset.chain_asset_id || row.asset.symbol}-${row.asset.asset_key}`" class="grid grid-cols-[36px_minmax(0,1fr)] gap-x-3 gap-y-2 py-4 sm:grid-cols-[36px_minmax(0,1fr)_minmax(160px,auto)] sm:items-center">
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
            {{ row.asset.standard }}
            <span aria-hidden="true"> · </span>
            <a
              v-if="transactionsHref(row.asset)"
              :href="transactionsHref(row.asset)"
              class="text-consoleLink underline decoration-dotted underline-offset-2 hover:decoration-solid"
            >{{ transactionLabel(row.asset) }}</a>
            <template v-else>{{ transactionLabel(row.asset) }}</template>
            <template v-if="activityAt(row.asset)">
              <span aria-hidden="true"> · </span>last activity {{ activityAt(row.asset) }}
            </template>
          </div>
        </div>

        <div class="col-start-2 min-w-0 text-left sm:col-start-3 sm:text-right">
          <div
            class="break-words font-mono text-lg font-semibold tabular-nums text-consoleText"
            :title="confirmed(row.asset).exact"
          >
            {{ confirmed(row.asset).text }}<span v-if="confirmed(row.asset).truncated" aria-hidden="true">…</span>
            <span class="ml-1 text-[13px] font-normal text-consoleTextDim">{{ row.asset.symbol }}</span>
          </div>
          <!-- The USD figure under the amount it values, or "-" when there is no
               eligible reference. The swatch is the colour of this asset's slice
               in the chart below, so the two cards read together. The caveat
               travels with the figure, not only in the caption: a row read on
               its own must not look corroborated. -->
          <div class="mt-1 flex flex-wrap items-center justify-start gap-1.5 text-sm tabular-nums text-consoleText sm:justify-end">
            <span class="h-2.5 w-2.5 shrink-0 rounded-sm" :style="{ background: hueOf(row) }" aria-hidden="true" />
            <template v-if="row.usd !== null">
              <span :title="usdOf(row).exact"><span v-if="usdOf(row).truncated">≈ </span>{{ usdOf(row).text }}</span>
              <span class="text-[13px] font-normal text-consoleTextDim">USD</span>
              <span v-if="row.provisional" class="text-[13px] text-consoleWarning">({{ row.reason }})</span>
            </template>
            <span v-else class="text-consoleTextDim">Unvalued · {{ row.reason }}</span>
          </div>
          <div
            v-if="hasPending(row.asset)"
            class="mt-1 break-words text-[13px] font-medium tabular-nums text-consoleWarning"
            :title="pending(row.asset).exact"
          >
            {{ pending(row.asset).text }}<span v-if="pending(row.asset).truncated" aria-hidden="true">…</span> pending
          </div>
          <!-- A sum over a fragment of the ledger is not a balance. The marker
               travels with the figure so a row read on its own cannot pass for
               one. -->
          <div
            v-if="!row.asset.history_complete"
            class="mt-1 text-[13px] font-medium text-consoleWarning"
            data-history="partial"
          >
            partial — history {{ historyWord(row.asset) }}
          </div>
        </div>
      </li>
    </ul>
  </section>

  <!-- Valued in USD. A card of its own, but the same component: it values
       exactly the rows the card above fetched, and two components fetching the
       same endpoint could disagree about what the wallet holds. Hidden in every
       state where there are no rows to value. -->
  <section
    v-if="!loading && !error && balances.length"
    class="wallet-usd mt-6 rounded-lg border border-consoleLine bg-consoleSurface p-5 text-consoleText"
    aria-labelledby="wallet-valuation-heading"
  >
    <div class="flex flex-wrap items-baseline justify-between gap-x-3">
      <h2 id="wallet-valuation-heading" class="text-lg font-semibold text-consoleText">Valued in USD</h2>
      <p class="tabular-nums text-xl font-semibold text-consoleText" :title="totalUsd.exact">
        <span v-if="valuation.segments.length || !valuation.unvalued.length">
          <span v-if="totalUsd.truncated">≈ </span>{{ totalUsd.text }}
          <span class="ml-1 text-[13px] font-normal text-consoleTextDim">USD</span>
        </span>
        <span v-else class="text-base font-medium text-consoleTextDim">Unknown</span>
      </p>
    </div>

    <p class="mt-2 text-sm leading-6 text-consoleTextDim">
      Confirmed balances at market reference prices. These do not lock a payment price and do not
      change any crypto balance.
    </p>
    <p v-if="unvaluedNote" class="mt-1 text-sm leading-6 text-consoleWarning">{{ unvaluedNote }}</p>
    <p v-if="partialNote" class="mt-1 text-sm leading-6 text-consoleWarning">{{ partialNote }}</p>
    <p v-if="provisionalNote" class="mt-1 text-sm leading-6 text-consoleWarning">{{ provisionalNote }}</p>

    <!-- Only priced assets get a slice; an unvalued asset has no share to draw,
         and inventing one would put a guess on the screen. The chart is read
         without its colours too: the host's label carries every share as a
         figure, the legend names every slice, and each asset's USD figure is
         in the Balances rows beside the same swatch. -->
    <div v-if="valuation.segments.length > 1" ref="chartHost" class="mt-2" role="img" :aria-label="shareLabel">
      <PieChart :data="pieData" :options="pieOptions" />
    </div>
  </section>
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
// Record details show every digit, including variable-scale XRPL assets whose
// catalog decimals is null. Input length is always enough for its fraction.
const confirmed = (asset: AssetBalance) => formatAssetAmount(asset.confirmed_amount, String(asset.confirmed_amount).length);
const pending = (asset: AssetBalance) => formatAssetAmount(asset.pending_amount, String(asset.pending_amount).length);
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
    // Geometry only. The exact figure is in the tooltip and in the Balances
    // rows, and never passes through this number.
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
  // Identity is never colour alone: the legend names every slice, the host's
  // label spells out each share, and the Balances rows print each USD figure
  // beside the same swatch.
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
   3:1 against white, which is why every swatch sits beside its symbol and USD
   figure in the Balances rows, and the chart's label spells out every share. */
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
