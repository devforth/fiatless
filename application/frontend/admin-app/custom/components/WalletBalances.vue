<template>
  <!-- The injected area defaults to a dim text colour in dark mode, so the panel names its own. -->
  <section
    class="wallet-usd mt-6 rounded-lg border border-consoleLine bg-consoleSurface p-5 text-consoleText"
    aria-labelledby="wallet-balances-heading"
  >
    <LiveUpdates :topics="['balances', 'prices']" @change="reload" />
    <h2 id="wallet-balances-heading" class="mb-3 text-lg font-semibold text-consoleText">Balances</h2>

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
        class="grid grid-cols-[36px_minmax(0,1fr)] gap-x-3 gap-y-2 py-4 sm:grid-cols-[36px_minmax(0,1fr)_minmax(160px,auto)] sm:items-center"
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

        <div class="col-start-2 min-w-0 text-left sm:col-start-3 sm:text-right">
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
            <span class="h-2.5 w-2.5 shrink-0 rounded-sm" :style="{ background: hueOf(row) }" aria-hidden="true" />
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

  <!-- Same component on purpose: a second fetch of the balances could disagree about what the wallet holds. -->
  <section
    v-if="!loading && !error && balances.length"
    class="wallet-usd mt-6 rounded-lg border border-consoleLine bg-consoleSurface p-5 text-consoleText"
    aria-labelledby="wallet-valuation-heading"
  >
    <div class="flex flex-wrap items-baseline justify-between gap-x-3">
      <h2 id="wallet-valuation-heading" class="text-lg font-semibold text-consoleText">
        Valued in USD<InfoTip text="Confirmed balances at reference prices." />
      </h2>
      <p class="tabular-nums text-xl font-semibold text-consoleText" :title="totalUsd.exact">
        <span v-if="valuation.segments.length || !valuation.unvalued.length">
          <span v-if="totalUsd.truncated">≈ </span>{{ totalUsd.text }}
          <span class="ml-1 text-[13px] font-normal text-consoleTextDim">USD</span>
        </span>
        <span v-else class="text-base font-medium text-consoleTextDim">Unknown</span>
      </p>
    </div>

    <p v-if="unvaluedNote" class="mt-1 text-sm leading-6 text-consoleWarning">{{ unvaluedNote }}</p>
    <p v-if="provisionalNote" class="mt-1 text-sm leading-6 text-consoleWarning">{{ provisionalNote }}</p>

    <div v-if="valuation.segments.length > 1" ref="chartHost" class="mt-2" role="img" :aria-label="shareLabel">
      <PieChart :data="pieData" :options="pieOptions" />
    </div>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { PieChart, Skeleton } from "@/afcl";

import InfoTip from "./InfoTip.vue";
import LiveUpdates from "./LiveUpdates.vue";
import { chainLogoSrc } from "../shared/chainLogo";
import { formatConsoleDateTime } from "../shared/consoleDate";
import { walletTransactionsHref } from "../shared/consoleUrl";
import { formatAssetAmount, isNonZeroExactDecimal, USD_DECIMALS } from "../shared/exactDecimal";
import type { Rate, RatesResponse } from "../shared/rates";
import { consoleGet, consoleReply, errorMessageOf } from "../shared/api";
import { type AssetBalance, type AssetValue, chartLabel, valueWallet } from "../lib/walletValuation";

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
const transactionLabel = (asset: AssetBalance) =>
  `${asset.transaction_count} ${asset.transaction_count === "1" ? "transaction" : "transactions"}`;
// No chain_asset_id, no link: an unfiltered link would open every wallet's history.
const transactionsHref = (asset: AssetBalance) =>
  asset.chain_asset_id ? walletTransactionsHref(String(props.record?.id), asset.chain_asset_id) : "";

// null = the rates request failed ("unreachable"); [] = the service is up but prices nothing ("unrated").
const rates = ref<Rate[] | null>(null);
const now = ref(Date.now());

const valuation = computed(() => valueWallet(balances.value, rates.value, now.value));
const totalUsd = computed(() => formatAssetAmount(valuation.value.total, USD_DECIMALS));
const usdOf = (row: AssetValue) => formatAssetAmount(row.usd, USD_DECIMALS);
const percent = (row: AssetValue) => `${(row.share * 100).toFixed(1)}%`;
const hueOf = (row: AssetValue) => (row.usd === null ? "var(--wallet-usd-unknown)" : `var(--wallet-usd-${row.hue})`);

const unvaluedNote = computed(() => {
  const missing = valuation.value.unvalued.length;
  const total = valuation.value.rows.length;
  return missing ? `${missing} of ${total} ${total === 1 ? "asset" : "assets"} not valued.` : "";
});

const provisionalNote = computed(() => {
  const names = valuation.value.provisional.map((row) => row.asset.symbol).join(", ");
  return names ? `${names}: provisional rate.` : "";
});

const shareLabel = computed(
  () =>
    `Share of the valued total: ${valuation.value.segments
      .map((segment) => `${segment.asset.symbol} ${percent(segment)}`)
      .join(", ")}`,
);

// Apex needs concrete colours, so the palette is read off the DOM; paletteEpoch re-reads it on a theme toggle.
const chartHost = ref<HTMLElement | null>(null);
const paletteEpoch = ref(0);
let themeWatcher: MutationObserver | null = null;

const hueHex = (row: AssetValue) => {
  void paletteEpoch.value;
  const host = chartHost.value;
  const name = row.usd === null ? "--wallet-usd-unknown" : `--wallet-usd-${row.hue}`;
  const resolved = host ? getComputedStyle(host).getPropertyValue(name).trim() : "";
  // Before mount: the neutral, not Apex's own palette.
  return resolved || "#c3c2b7";
};

const pieData = computed(() =>
  valuation.value.segments.map((segment) => ({
    label: chartLabel(segment.asset.symbol),
    // Geometry only; exact figures never pass through this number.
    amount: segment.share,
    color: hueHex(segment),
    usd: usdOf(segment).text,
    percent: percent(segment),
  })),
);

const pieOptions = computed(() => ({
  chart: { height: 240, type: "pie" as const },
  // AdminForth's defaults print the value as "<n>k" in the centre, which turns a share into a false "1k".
  plotOptions: { pie: { donut: { labels: { show: false } } } },
  // Never colour alone: the legend, the host's label and the Balances rows all name each slice.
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
  // AdminForth toggles the theme via the root's class; the chart holds resolved hexes, so it must be told.
  themeWatcher = new MutationObserver(() => (paletteEpoch.value += 1));
  themeWatcher.observe(document.documentElement, { attributes: true, attributeFilter: ["class"] });
});

onBeforeUnmount(() => {
  clearInterval(clock);
  themeWatcher?.disconnect();
});
</script>

<style scoped>
/* Slot order matches walletValuation.ts; some light steps are under 3:1, so no swatch appears without its label. */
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
