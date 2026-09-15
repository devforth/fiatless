<template>
  <section class="space-y-6 p-6 text-gray-900 dark:text-gray-100" :aria-busy="loading">
    <div class="flex flex-wrap items-start justify-between gap-3">
      <div>
        <h1 class="text-2xl font-semibold">USD reference rates</h1>
        <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">
          Market reference prices. These do not lock a payment price or change crypto balances.
        </p>
      </div>
      <button type="button" class="rounded border border-gray-300 px-4 py-2 text-sm disabled:opacity-50 dark:border-gray-600" :disabled="loading" @click="refresh">
        {{ loading ? "Refreshing…" : "Refresh" }}
      </button>
    </div>

    <p v-if="testnet" class="rounded border border-amber-300 bg-amber-50 p-3 text-sm text-amber-900 dark:border-amber-700 dark:bg-amber-950 dark:text-amber-200">
      Testnet simulation: these are mainnet market references. Testnet coins have no redeemable USD value.
    </p>
    <p v-if="error" role="alert" class="rounded border border-red-300 p-3 text-sm text-red-700 dark:text-red-300">
      {{ error }}<span v-if="snapshot"> Displayed values are from the last successful refresh.</span>
    </p>
    <p v-if="!snapshot && loading" role="status">Loading reference rates…</p>

    <template v-if="snapshot">
      <div class="space-y-1 text-sm text-gray-500 dark:text-gray-400">
        <p v-if="!snapshot.collection_enabled">Rate collection is disabled. Stored observations expire normally.</p>
        <p>Last screen refresh: {{ date(loadedAt) }}. Refreshes every 30 seconds.</p>
        <p>Fresh requires agreement between recent, timestamped sources. Degraded, disputed, stale, and unavailable rates are not eligible references.</p>
      </div>

      <div class="overflow-x-auto rounded border border-gray-200 dark:border-gray-700">
        <table class="w-full text-left text-sm">
          <caption class="sr-only">Current USD reference prices and freshness</caption>
          <thead class="bg-gray-50 dark:bg-gray-800">
            <tr><th>Asset</th><th>USD price</th><th>Status</th><th>Contributing sources</th><th>As of</th><th>Expires</th><th>Eligible reference rate</th></tr>
          </thead>
          <tbody class="divide-y divide-gray-200 dark:divide-gray-700">
            <tr v-for="rate in snapshot.data" :key="rate.coin_id">
              <th scope="row">{{ rate.coin_code.toUpperCase() }}/USD</th>
              <td class="whitespace-nowrap tabular-nums" :title="formatAssetAmount(rate.price).exact">
                {{ formatAssetAmount(rate.price).text }}<span v-if="formatAssetAmount(rate.price).truncated">…</span>
              </td>
              <td :class="referenceState(rate, now).status === 'fresh' ? 'text-green-700 dark:text-green-400' : 'text-amber-700 dark:text-amber-300'">
                {{ referenceState(rate, now).status }}
              </td>
              <td>{{ rate.source_count }}<span v-if="rate.sources.length"> · {{ rate.sources.join(", ") }}</span></td>
              <td>{{ date(rate.as_of) }}</td>
              <td>{{ date(rate.expires_at) }}</td>
              <td>{{ referenceState(rate, now).eligible ? "Yes" : "No" }}</td>
            </tr>
            <tr v-if="!snapshot.data.length"><td colspan="7">No rates are available yet.</td></tr>
          </tbody>
        </table>
      </div>

      <section class="space-y-3" aria-labelledby="providers-heading">
        <h2 id="providers-heading" class="text-lg font-semibold">Providers</h2>
        <div class="overflow-x-auto rounded border border-gray-200 dark:border-gray-700">
          <table class="w-full text-left text-sm">
            <caption class="sr-only">Provider request times and failures</caption>
            <thead class="bg-gray-50 dark:bg-gray-800">
              <tr><th>Provider</th><th>Last attempt</th><th>Last successful response</th><th>Next poll</th><th>Collection status</th></tr>
            </thead>
            <tbody class="divide-y divide-gray-200 dark:divide-gray-700">
              <tr v-for="provider in snapshot.providers" :key="provider.provider">
                <th scope="row">{{ provider.provider }}</th>
                <td>{{ date(provider.last_attempt_at) }}</td>
                <td>{{ date(provider.last_success_at) }}</td>
                <td>{{ date(provider.next_poll_at) }}</td>
                <td>
                  <span v-if="provider.last_error_code" class="text-red-700 dark:text-red-300">{{ provider.last_error_code }} · {{ provider.consecutive_failures }} consecutive failures</span>
                  <span v-else>{{ provider.last_success_at ? "Last request succeeded" : "No successful response yet" }}</span>
                </td>
              </tr>
              <tr v-if="!snapshot.providers.length"><td colspan="5">No provider activity recorded yet.</td></tr>
            </tbody>
          </table>
        </div>
      </section>

      <section class="space-y-3" aria-labelledby="sources-heading">
        <h2 id="sources-heading" class="text-lg font-semibold">Source control</h2>
        <p class="text-sm">
          <strong>{{ grid.mapped }}</strong> mapped {{ grid.mapped === 1 ? "source" : "sources" }}
          across {{ grid.coins.length }} {{ grid.coins.length === 1 ? "coin" : "coins" }}
          and {{ grid.providers.length }} {{ grid.providers.length === 1 ? "provider" : "providers" }} ·
          <strong v-if="grid.excluded" class="text-red-700 dark:text-red-300">{{ grid.excluded }} not counting</strong>
          <span v-else>none excluded</span> ·
          <strong v-if="grid.silent" class="text-amber-700 dark:text-amber-300">{{ grid.silent }} reporting nothing</strong>
          <span v-else>all reporting</span>
        </p>
        <p v-if="sourceError" role="alert" class="rounded border border-red-300 p-3 text-sm text-red-700 dark:text-red-300">{{ sourceError }}</p>

        <!--
          The exceptional state gets the space. A disabled pair is the only
          reason an operator opens this section, so it is spelled out in full
          with the evidence the backend recorded, above the grid and without
          anyone having to click. Re-admitting is the safe direction, so its
          control sits here in the open; disabling does not, and lives behind
          selecting one pair below.
        -->
        <div
          v-if="excluded.length"
          class="space-y-4 rounded border-2 border-red-500 p-4 dark:border-red-500"
          aria-labelledby="excluded-heading"
          role="group"
        >
          <h3 id="excluded-heading" class="font-semibold text-red-800 dark:text-red-200">
            {{ excluded.length }} {{ excluded.length === 1 ? "source is" : "sources are" }} not counting towards the USD reference
          </h3>
          <article
            v-for="source in excluded"
            :key="pairOf(source)"
            class="space-y-1 border-t border-red-200 pt-3 text-sm first:border-t-0 first:pt-0 dark:border-red-900"
          >
            <div class="flex flex-wrap items-start justify-between gap-3">
              <p class="font-semibold">{{ source.coin_code.toUpperCase() }} · {{ source.provider }}</p>
              <Button
                v-if="mayConfigure"
                :disabled="pending !== null"
                :loader="pending === pairOf(source)"
                @click="setEnabled(source, true, 'operator review')"
              >Enable</Button>
            </div>
            <p v-if="source.reason">{{ source.reason }}</p>
            <p v-if="source.detail" class="text-gray-500 dark:text-gray-400">{{ source.detail }}</p>
            <p v-if="hasEvidence(source)" class="tabular-nums text-gray-500 dark:text-gray-400">
              <span v-if="source.observed" :title="source.observed.exact">Reported {{ source.observed.text }}<span v-if="source.observed.truncated">…</span></span>
              <span v-if="source.median" :title="source.median.exact"> · peer median {{ source.median.text }}<span v-if="source.median.truncated">…</span></span>
              <span v-if="source.deviation_bps !== null"> · {{ source.deviation_bps }} bps away</span>
            </p>
            <p class="tabular-nums text-gray-500 dark:text-gray-400">
              <span v-if="source.reporting" :title="source.reporting.exact">Now reporting {{ source.reporting.text }}<span v-if="source.reporting.truncated">…</span> · source time {{ date(source.reporting_at, "Unknown") }}</span>
              <span v-else>Now reporting nothing</span>
            </p>
            <p v-if="source.changed_at || source.changed_by" class="text-gray-500 dark:text-gray-400">
              Changed {{ date(source.changed_at) }} by {{ source.changed_by || "—" }}
            </p>
          </article>
        </div>

        <p class="text-sm text-gray-500 dark:text-gray-400">
          One cell per mapped coin and provider. A disabled source keeps being polled and keeps
          reporting; its price simply stops counting towards the reference until someone clears it.
          The backend decides when to exclude one on its own and records the evidence here.
          Select a cell for that pair's detail and its control.
        </p>
        <ul class="flex flex-wrap gap-x-5 gap-y-1 text-xs text-gray-500 dark:text-gray-400">
          <li v-for="state in legend" :key="state">
            <span aria-hidden="true" :class="['mr-1 inline-block rounded px-1 text-center font-bold', cellClass[state]]">{{ cellGlyph[state] }}</span>{{ cellWord[state] }}
          </li>
        </ul>
        <div class="overflow-x-auto rounded border border-gray-200 dark:border-gray-700">
          <table class="text-left text-sm">
            <caption class="sr-only">
              Mapped rate sources: one row per coin, one column per provider. Each cell states
              whether that pair counts towards the USD reference, is mapped but reporting nothing,
              is not counting, or has no market on that provider.
            </caption>
            <thead class="bg-gray-50 dark:bg-gray-800">
              <tr>
                <td class="grid-head"><span class="sr-only">Asset</span></td>
                <th v-for="provider in grid.providers" :key="provider" scope="col" class="grid-head whitespace-nowrap text-center text-xs font-medium">
                  {{ provider }}
                </th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="row in grid.coins" :key="row.coin_code">
                <th scope="row" class="grid-head whitespace-nowrap">{{ row.coin_code.toUpperCase() }}</th>
                <td v-for="(cell, column) in row.cells" :key="grid.providers[column]" class="grid-cell text-center">
                  <button
                    v-if="cell"
                    type="button"
                    class="h-7 w-14 rounded text-center align-middle leading-none focus:outline-none focus:ring-2 focus:ring-blue-500"
                    :class="[cellClass[sourceState(cell)], selectedPair === pairOf(cell) ? 'ring-2 ring-blue-600' : '']"
                    :aria-label="cellLabel(row.coin_code, grid.providers[column], cell)"
                    :title="cellLabel(row.coin_code, grid.providers[column], cell)"
                    :aria-expanded="selectedPair === pairOf(cell)"
                    aria-controls="source-detail"
                    @click="select(cell)"
                  ><span aria-hidden="true">{{ cellGlyph[sourceState(cell)] }}</span></button>
                  <span v-else class="inline-block h-7 w-14 rounded align-middle leading-7" :class="cellClass.unmapped">
                    <span class="sr-only">{{ cellLabel(row.coin_code, grid.providers[column], null) }}</span>
                    <span aria-hidden="true">{{ cellGlyph.unmapped }}</span>
                  </span>
                </td>
              </tr>
              <tr v-if="!grid.coins.length">
                <td :colspan="grid.providers.length + 1">No coin has a provider mapping yet.</td>
              </tr>
            </tbody>
          </table>
        </div>

        <!--
          The one place the destructive control exists: on the single pair the
          operator selected, never repeated per row at rest.
        -->
        <!-- The container exists whether or not a pair is selected, so every
             cell's aria-controls resolves to a real element. -->
        <div id="source-detail">
          <div v-if="selected" class="space-y-3 rounded border border-gray-300 p-4 text-sm dark:border-gray-600">
          <div class="flex flex-wrap items-start justify-between gap-3">
            <div>
              <h3 class="text-base font-semibold">{{ selected.coin_code.toUpperCase() }} · {{ selected.provider }}</h3>
              <p>{{ cellWord[sourceState(selected)] }}</p>
            </div>
            <div class="flex gap-2">
              <Button
                v-if="mayConfigure && selected.enabled"
                variant="danger"
                :disabled="pending !== null"
                :loader="pending === selectedPair"
                @click="askToDisable(selected)"
              >Disable</Button>
              <Button
                v-else-if="mayConfigure"
                :disabled="pending !== null"
                :loader="pending === selectedPair"
                @click="setEnabled(selected, true, 'operator review')"
              >Enable</Button>
              <Button variant="secondary" @click="selectedPair = null">Close</Button>
            </div>
          </div>
          <dl class="grid gap-x-6 gap-y-3 sm:grid-cols-2">
            <div>
              <dt class="font-medium text-gray-500 dark:text-gray-400">Now reporting</dt>
              <dd class="tabular-nums" :title="selected.reporting?.exact">
                <template v-if="selected.reporting">{{ selected.reporting.text }}<span v-if="selected.reporting.truncated">…</span></template>
                <template v-else>—</template>
              </dd>
            </div>
            <div>
              <dt class="font-medium text-gray-500 dark:text-gray-400">Source time</dt>
              <dd>{{ selected.reporting ? date(selected.reporting_at, "Unknown") : "—" }}</dd>
            </div>
            <div>
              <dt class="font-medium text-gray-500 dark:text-gray-400">Why</dt>
              <dd>
                <template v-if="hasEvidence(selected)">
                  <p v-if="selected.reason">{{ selected.reason }}</p>
                  <p v-if="selected.detail" class="text-gray-500 dark:text-gray-400">{{ selected.detail }}</p>
                  <p class="tabular-nums text-gray-500 dark:text-gray-400">
                    <span v-if="selected.observed" :title="selected.observed.exact">Reported {{ selected.observed.text }}<span v-if="selected.observed.truncated">…</span></span>
                    <span v-if="selected.median" :title="selected.median.exact"> · peer median {{ selected.median.text }}<span v-if="selected.median.truncated">…</span></span>
                    <span v-if="selected.deviation_bps !== null"> · {{ selected.deviation_bps }} bps away</span>
                  </p>
                </template>
                <template v-else>—</template>
              </dd>
            </div>
            <div>
              <dt class="font-medium text-gray-500 dark:text-gray-400">Changed</dt>
              <dd>
                <template v-if="selected.changed_at || selected.changed_by">
                  <p>{{ date(selected.changed_at) }}</p>
                  <p class="text-gray-500 dark:text-gray-400">{{ selected.changed_by || "—" }}</p>
                </template>
                <template v-else>—</template>
              </dd>
            </div>
          </dl>
          </div>
        </div>
      </section>

      <Dialog ref="disableDialog" header="Stop counting this source" :buttons="disableButtons">
        <div class="space-y-3 text-sm">
          <p>
            <strong>{{ disabling?.coin_code.toUpperCase() }} · {{ disabling?.provider }}</strong>
            stops contributing to the USD reference until someone re-enables it. Its observations
            keep arriving and stay visible on this page; they no longer count.
          </p>
          <label class="block">
            <span class="mb-1 block font-medium">Why are you disabling it?</span>
            <Input type="text" fullWidth v-model="disableReason" placeholder="Quoting a market that has not traded since Tuesday" />
          </label>
          <p class="text-gray-500 dark:text-gray-400">
            Required, and recorded against your name in the console audit trail before the change is attempted.
          </p>
        </div>
      </Dialog>

      <section class="space-y-2" aria-labelledby="observations-heading">
        <h2 id="observations-heading" class="text-lg font-semibold">Source observations</h2>
        <p class="text-sm text-gray-500 dark:text-gray-400">Receiving a response does not establish when its market price last changed. Observations can include excluded or stale sources.</p>
        <details v-for="rate in snapshot.data" :key="rate.coin_id" class="rounded border border-gray-200 p-3 dark:border-gray-700">
          <summary class="cursor-pointer text-sm font-medium">{{ rate.coin_code.toUpperCase() }} · {{ rate.observations.length }} observations</summary>
          <ul class="mt-3 space-y-3 text-sm">
            <li v-for="observation in rate.observations" :key="observation.provider">
              <p>{{ observation.provider }} · {{ observation.instrument }} · <span :title="formatAssetAmount(observation.price).exact">{{ formatAssetAmount(observation.price).text }}<span v-if="formatAssetAmount(observation.price).truncated">…</span></span> {{ observation.quote_currency }}</p>
              <p class="text-gray-500 dark:text-gray-400">Source time: {{ date(observation.source_updated_at, "Unknown") }} · Received: {{ date(observation.received_at) }}</p>
            </li>
          </ul>
          <p v-if="!rate.observations.length" class="mt-2 text-sm text-gray-500 dark:text-gray-400">No observations yet.</p>
        </details>
      </section>
      <p v-if="usesCoinranking" class="text-sm text-gray-500 dark:text-gray-400">
        Data provided by <a href="https://coinranking.com" target="_blank" rel="noopener noreferrer" class="underline">Coinranking</a>.
      </p>
    </template>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { useRoute } from "vue-router";
import { Button, Dialog, Input } from "@/afcl";
import { useCoreStore } from "@/stores/core";
import { can } from "./can";
import { formatAssetAmount } from "./exactDecimal";
import { formatConsoleDateTime } from "./consoleDate";
import {
  applyConfirmedSource,
  referenceState,
  sourceGrid,
  sourceRows,
  sourceState,
  type RatesResponse,
  type SourceRow,
  type SourceState,
} from "./rates";

const route = useRoute();
// A console page is routed, not injected, so no adminUser prop arrives: the
// session comes from the same store AdminForth passes to the injections. The
// console route and the backend enforce the same key; this only decides rendering.
const coreStore = useCoreStore();
const mayConfigure = computed(() => can(coreStore.adminUser, "custom:rate_sources.configure"));
const testnet = computed(() => route.meta.mode !== "mainnet");
const snapshot = ref<RatesResponse | null>(null);
const loading = ref(false);
const error = ref("");
const loadedAt = ref<string | null>(null);
const now = ref(Date.now());
const usesCoinranking = computed(() => snapshot.value?.providers.some((provider) => provider.provider === "coinranking") ||
  snapshot.value?.data.some((rate) => rate.observations.some((observation) => observation.provider === "coinranking")));
const date = (value: string | null, missing = "—") => formatConsoleDateTime(value) || missing;

const sources = computed<SourceRow[]>(() => (snapshot.value ? sourceRows(snapshot.value) : []));
const grid = computed(() => sourceGrid(sources.value));
// sourceRows already sorts disabled pairs first, so this list is in its order.
const excluded = computed(() => sources.value.filter((source) => !source.enabled));
const pairOf = (source: { coin_code: string; provider: string }) => `${source.coin_code}/${source.provider}`;
const hasEvidence = (source: SourceRow) =>
  Boolean(source.reason || source.detail || source.observed || source.median) ||
  source.deviation_bps !== null;

/**
 * Each state carries a shape and a weight of its own, not only a colour: a
 * screenshot in greyscale and an operator who cannot separate red from green
 * both have to be able to read this grid. Excluded is the only filled cell,
 * so it is what the eye lands on first.
 */
const legend: SourceState[] = ["counting", "silent", "excluded", "unmapped"];
const cellGlyph: Record<SourceState, string> = {
  counting: "✓",
  silent: "!",
  excluded: "✕",
  unmapped: "·",
};
const cellClass: Record<SourceState, string> = {
  counting: "border border-gray-300 text-green-700 dark:border-gray-600 dark:text-green-400",
  silent: "border-2 border-dashed border-amber-600 font-bold text-amber-700 dark:border-amber-400 dark:text-amber-300",
  excluded: "border-2 border-red-800 bg-red-600 font-bold text-white dark:border-red-300 dark:bg-red-700",
  unmapped: "border border-dotted border-gray-300 text-gray-400 dark:border-gray-700 dark:text-gray-500",
};
const cellWord: Record<SourceState, string> = {
  counting: "counting towards the reference",
  silent: "mapped, reporting nothing",
  excluded: "not counting towards the reference",
  unmapped: "no market on this provider",
};
const cellLabel = (coin: string, provider: string, cell: SourceRow | null) =>
  `${coin.toUpperCase()} on ${provider}: ${cellWord[sourceState(cell)]}`;

/**
 * The selected pair is held by key, never as a copied row, so the panel keeps
 * following the snapshot: after a refresh, or after the backend confirms a
 * change, it shows the state the backend last reported rather than a stale one.
 */
const selectedPair = ref<string | null>(null);
const selected = computed(() => sources.value.find((source) => pairOf(source) === selectedPair.value) ?? null);
const select = (source: SourceRow) => {
  selectedPair.value = selectedPair.value === pairOf(source) ? null : pairOf(source);
};

/** The pair whose change is in flight, so two clicks cannot race one another. */
const pending = ref<string | null>(null);
const sourceError = ref("");
const disabling = ref<SourceRow | null>(null);
const disableReason = ref("");
const disableDialog = ref<{ open: () => void } | null>(null);

function askToDisable(source: SourceRow) {
  disabling.value = source;
  disableReason.value = "";
  sourceError.value = "";
  disableDialog.value?.open();
}

// A blank reason cannot be submitted: the operator's own words are the only
// account of why evidence was removed, and "" would leave none.
const disableButtons = computed(() => [
  {
    label: "Disable this source",
    options: { variant: "danger", disabled: disableReason.value.trim() === "" },
    onclick: (dialog: { hide: () => void }) => {
      const target = disabling.value;
      const reason = disableReason.value.trim();
      if (!target || reason === "") return;
      dialog.hide();
      void setEnabled(target, false, reason);
    },
  },
  {
    label: "Cancel",
    options: { variant: "secondary" },
    onclick: (dialog: { hide: () => void }) => dialog.hide(),
  },
]);

/**
 * Nothing is applied optimistically. The row keeps showing the state the
 * backend last confirmed until the backend confirms another one, so a refused
 * or unreachable change reads as a failure rather than as the change.
 */
async function setEnabled(
  source: { coin_code: string; provider: string },
  enabled: boolean,
  reason: string,
) {
  if (pending.value !== null) return;
  pending.value = pairOf(source);
  sourceError.value = "";
  try {
    const response = await fetch("/admin/api/rates/sources", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ coin_code: source.coin_code, provider: source.provider, enabled, reason }),
      signal: AbortSignal.timeout(15000),
    });
    const body: unknown = await response.json().catch(() => null);
    if (!response.ok) {
      const stated = (body as { error?: unknown } | null)?.error;
      throw new Error(
        typeof stated === "string" && stated !== ""
          ? stated
          : `Could not change ${pairOf(source)} (${response.status}).`,
      );
    }
    if (snapshot.value) {
      snapshot.value.sources = applyConfirmedSource(snapshot.value.sources, body);
    }
  } catch (cause) {
    sourceError.value = `${pairOf(source)} is unchanged: ${cause instanceof Error ? cause.message : "the change could not be sent."}`;
  } finally {
    pending.value = null;
  }
}

let refreshTimer: ReturnType<typeof setInterval>;
let clockTimer: ReturnType<typeof setInterval>;
let request: AbortController | undefined;

async function refresh() {
  if (loading.value) return;
  loading.value = true;
  request = new AbortController();
  try {
    const response = await fetch("/admin/api/rates", {
      cache: "no-store",
      signal: AbortSignal.any([request.signal, AbortSignal.timeout(15000)]),
    });
    if (!response.ok) throw new Error(`Could not refresh rates (${response.status}).`);
    const body: RatesResponse = await response.json();
    if (!Array.isArray(body.data) || !Array.isArray(body.providers) || body.quote_currency !== "USD") {
      throw new Error("The rates response is unavailable.");
    }
    snapshot.value = body;
    loadedAt.value = new Date().toISOString();
    error.value = "";
  } catch (cause) {
    error.value = cause instanceof Error && cause.message.startsWith("Could not refresh rates")
      ? cause.message : "Could not refresh rates. Try again shortly.";
  } finally {
    now.value = Date.now();
    loading.value = false;
  }
}

onMounted(() => {
  void refresh();
  refreshTimer = setInterval(() => void refresh(), 30000);
  clockTimer = setInterval(() => { now.value = Date.now(); }, 1000);
});
onBeforeUnmount(() => {
  clearInterval(refreshTimer);
  clearInterval(clockTimer);
  request?.abort();
});
</script>

<style scoped>
th, td { padding: 0.75rem; vertical-align: top; }
/* The grid earns its compactness here: the wide padding above is for the
   reading tables, not for a cell that holds one glyph. */
th.grid-head, td.grid-head, td.grid-cell { padding: 0.25rem 0.5rem; vertical-align: middle; }
</style>
