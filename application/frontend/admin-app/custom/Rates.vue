<template>
  <section class="rates-page space-y-4 p-6 text-consoleText" :aria-busy="loading">
    <div class="flex flex-wrap items-start justify-between gap-3">
      <div class="min-w-0 flex-1">
        <h1 class="text-xl font-semibold tracking-tight">USD reference rates</h1>
        <p class="mt-1 text-sm text-consoleTextDim">
          Market reference prices. These do not lock a payment price or change crypto balances. A coin with no eligible reference is shown unvalued on Overview, never at zero.
        </p>
      </div>
      <div class="flex shrink-0 flex-wrap items-center gap-3">
        <span v-if="loadedAt" class="text-xs text-consoleTextDim" :title="date(loadedAt)">Read at {{ tableDate(loadedAt) }} · every 30 s</span>
        <button type="button" class="h-8 rounded border border-consoleLineLoud bg-consoleRaised px-3 text-sm hover:bg-consoleSurface disabled:opacity-50" :disabled="loading" @click="refresh">
          {{ loading ? "Refreshing…" : "Refresh" }}
        </button>
      </div>
    </div>

    <p v-if="testnet" class="rounded border border-l-4 border-pillWarningEdge bg-consoleRaised px-3 py-2 text-sm text-consoleWarning">
      Testnet simulation: these are mainnet market references. Testnet coins have no redeemable USD value.
    </p>
    <p v-if="error" role="alert" class="rounded border border-pillNegativeEdge p-3 text-sm text-consoleNegative">
      {{ error }}<span v-if="snapshot"> Displayed values are from the last successful refresh.</span>
    </p>
    <p v-if="!snapshot && loading" role="status">Loading reference rates…</p>

    <template v-if="snapshot">
      <p v-if="!snapshot.collection_enabled" class="text-sm text-consoleWarning">Rate collection is disabled. Stored observations expire normally.</p>

      <section class="space-y-2" aria-labelledby="reference-heading">
      <h2 id="reference-heading" class="text-[15px] font-semibold">Reference rate per coin</h2>
      <div class="overflow-x-auto rounded border border-consoleLine bg-consoleSurface">
        <table class="w-full text-left text-sm">
          <caption class="sr-only">Current USD reference prices and freshness</caption>
          <thead class="bg-consoleRaised">
            <tr><th>Asset</th><th class="text-right">USD price</th><th>Status</th><th>Contributing sources</th><th>As of</th><th>Expires</th><th>Eligible reference rate</th></tr>
          </thead>
          <tbody class="divide-y divide-consoleLine">
            <tr v-for="rate in snapshot.data" :key="rate.coin_id">
              <th scope="row">{{ rate.coin_code.toUpperCase() }}/USD</th>
              <!-- console-figure, not just tabular-nums: the decimal points
                   only line up if the digits are MONO as well as tabular, and
                   a column of prices is read by comparing them. -->
              <td class="console-figure whitespace-nowrap" :title="formatAssetAmount(rate.price).exact">
                {{ formatAssetAmount(rate.price).text
                }}<span v-if="formatAssetAmount(rate.price).truncated" class="text-consoleWarning">…</span>
              </td>
              <td>
                <span class="rate-pill" :class="rateClass[referenceState(rate, now).status]">{{ referenceState(rate, now).status }}</span>
              </td>
              <td>{{ rate.source_count }}<span v-if="rate.sources.length"> · {{ rate.sources.join(", ") }}</span></td>
              <td class="font-mono text-consoleTextDim" :title="date(rate.as_of)">{{ tableDate(rate.as_of) }}</td>
              <td class="font-mono text-consoleTextDim" :title="date(rate.expires_at)">{{ tableDate(rate.expires_at) }}</td>
              <td class="text-consoleTextDim">{{ referenceState(rate, now).eligible ? "Eligible" : "Not eligible" }}</td>
            </tr>
            <tr v-if="!snapshot.data.length"><td colspan="7">No rates are available yet.</td></tr>
          </tbody>
        </table>
      </div>

      <p class="text-xs text-consoleTextDim">Fresh requires agreement between recent, timestamped sources. Degraded, disputed, stale, and unavailable rates are not eligible references.</p>
      </section>

      <div class="rates-controls">
      <section class="min-w-0 space-y-2" aria-labelledby="sources-heading">
        <h2 id="sources-heading" class="text-[15px] font-semibold">Source control</h2>
        <p class="text-sm">
          <strong>{{ grid.mapped }}</strong> mapped {{ grid.mapped === 1 ? "source" : "sources" }}
          across {{ grid.coins.length }} {{ grid.coins.length === 1 ? "coin" : "coins" }}
          and {{ grid.providers.length }} {{ grid.providers.length === 1 ? "provider" : "providers" }} ·
          <strong v-if="grid.excluded" class="text-consoleNegative">{{ grid.excluded }} not counting</strong>
          <span v-else>none excluded</span> ·
          <strong v-if="grid.silent" class="text-consoleWarning">{{ grid.silent }} reporting nothing</strong>
          <span v-else>all reporting</span>
        </p>
        <p v-for="provider in silentProviders" :key="provider.provider" class="rounded border border-pillWarningEdge bg-pillWarningFill px-3 py-2 text-xs">
          <strong>{{ provider.provider }}</strong> has no observations for any of its mapped coins.
          <span v-if="provider.last_error_code">The latest request failed: {{ provider.last_error_code }}.</span>
          <span v-else-if="!provider.last_success_at">No successful response is recorded.</span>
          <a :href="`#rate-provider-${provider.provider}`" class="text-consoleLink underline">Check provider →</a>
        </p>
        <p v-if="sourceError" role="alert" class="rounded border border-pillNegativeEdge p-3 text-sm text-consoleNegative">{{ sourceError }}</p>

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
          class="space-y-4 rounded border-2 border-pillNegativeEdge p-4"
          aria-labelledby="excluded-heading"
          role="group"
        >
          <h3 id="excluded-heading" class="font-semibold text-consoleNegative">
            {{ excluded.length }} {{ excluded.length === 1 ? "source is" : "sources are" }} not counting towards the USD reference
          </h3>
          <article
            v-for="source in excluded"
            :key="pairOf(source)"
            class="space-y-1 border-t border-pillNegativeEdge pt-3 text-sm first:border-t-0 first:pt-0"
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
            <p v-if="source.detail" class="text-consoleTextDim">{{ source.detail }}</p>
            <p v-if="hasEvidence(source)" class="tabular-nums text-consoleTextDim">
              <span v-if="source.observed" :title="source.observed.exact">Reported {{ source.observed.text }}<span v-if="source.observed.truncated">…</span></span>
              <span v-if="source.median" :title="source.median.exact"> · peer median {{ source.median.text }}<span v-if="source.median.truncated">…</span></span>
              <span v-if="source.deviation_bps !== null"> · {{ source.deviation_bps }} bps away</span>
            </p>
            <p class="tabular-nums text-consoleTextDim">
              <span v-if="source.reporting" :title="source.reporting.exact">Now reporting {{ source.reporting.text }}<span v-if="source.reporting.truncated">…</span> · source time {{ date(source.reporting_at, "Unknown") }}</span>
              <span v-else>Now reporting nothing</span>
            </p>
            <p v-if="source.changed_at || source.changed_by" class="text-consoleTextDim">
              Changed {{ date(source.changed_at) }} by {{ source.changed_by || "—" }}
            </p>
          </article>
        </div>

        <p class="text-xs text-consoleTextDim">Select a coin/provider pair for evidence and controls. Disabled sources keep being polled, but their prices do not count towards the reference.</p>
        <ul class="flex flex-wrap gap-x-5 gap-y-1 text-xs text-consoleTextDim">
          <li v-for="state in legend" :key="state">
            <span aria-hidden="true" :class="['mr-1 inline-block rounded px-1 text-center font-bold', cellClass[state]]">{{ cellGlyph[state] }}</span>{{ cellWord[state] }}
          </li>
        </ul>
        <div class="overflow-x-auto rounded border border-consoleLine">
          <table class="w-full text-left text-sm">
            <caption class="sr-only">
              Mapped rate sources: one row per coin, one column per provider. Each cell states
              whether that pair counts towards the USD reference, is mapped but reporting nothing,
              is not counting, or has no market on that provider.
            </caption>
            <thead class="bg-consoleRaised">
              <tr>
                <th scope="col" class="grid-head">Coin</th>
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
                    class="h-7 w-14 rounded text-center align-middle leading-none focus:outline-none focus:ring-2 focus:ring-consoleLink"
                    :class="[cellClass[sourceState(cell)], selectedPair === pairOf(cell) ? 'ring-2 ring-consoleLink' : '']"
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
          <div v-if="selected" class="space-y-3 rounded border border-consoleLine p-4 text-sm border-consoleLineStrong">
          <div class="flex flex-wrap items-start justify-between gap-3">
            <div>
              <h3 class="text-base font-semibold">{{ selected.coin_code.toUpperCase() }} · {{ selected.provider }}</h3>
              <p class="text-consoleTextDim">{{ cellWord[sourceState(selected)] }}</p>
              <a v-if="selectedProvider" :href="`#rate-provider-${selected.provider}`" class="text-consoleLink underline">Check provider →</a>
            </div>
            <!-- Disable is destructive and Close is not; 8px apart they were
                 separated by hue alone. -->
            <div class="flex gap-6">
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
              <dt class="font-medium text-consoleTextDim">Now reporting</dt>
              <dd class="tabular-nums" :title="selected.reporting?.exact">
                <template v-if="selected.reporting">{{ selected.reporting.text }}<span v-if="selected.reporting.truncated">…</span></template>
                <template v-else>—</template>
              </dd>
            </div>
            <div>
              <dt class="font-medium text-consoleTextDim">Source time</dt>
              <dd>{{ selected.reporting ? date(selected.reporting_at, "Unknown") : "—" }}</dd>
            </div>
            <div v-if="selectedProvider">
              <dt class="font-medium text-consoleTextDim">Provider last attempt</dt>
              <dd>{{ date(selectedProvider.last_attempt_at) }}<span v-if="selectedProvider.last_error_code" class="text-consoleNegative"> · {{ selectedProvider.last_error_code }}</span></dd>
            </div>
            <div v-if="selectedProvider">
              <dt class="font-medium text-consoleTextDim">Provider last success</dt>
              <dd>{{ date(selectedProvider.last_success_at, "No successful response recorded") }}<span v-if="selectedProvider.consecutive_failures"> · {{ selectedProvider.consecutive_failures }} consecutive {{ selectedProvider.consecutive_failures === 1 ? "failure" : "failures" }}</span></dd>
            </div>
            <div>
              <dt class="font-medium text-consoleTextDim">Why</dt>
              <dd>
                <template v-if="hasEvidence(selected)">
                  <p v-if="selected.reason">{{ selected.reason }}</p>
                  <p v-if="selected.detail" class="text-consoleTextDim">{{ selected.detail }}</p>
                  <p class="tabular-nums text-consoleTextDim">
                    <span v-if="selected.observed" :title="selected.observed.exact">Reported {{ selected.observed.text }}<span v-if="selected.observed.truncated">…</span></span>
                    <span v-if="selected.median" :title="selected.median.exact"> · peer median {{ selected.median.text }}<span v-if="selected.median.truncated">…</span></span>
                    <span v-if="selected.deviation_bps !== null"> · {{ selected.deviation_bps }} bps away</span>
                  </p>
                </template>
                <template v-else>—</template>
              </dd>
            </div>
            <div>
              <dt class="font-medium text-consoleTextDim">Changed</dt>
              <dd>
                <template v-if="selected.changed_at || selected.changed_by">
                  <p>{{ date(selected.changed_at) }}</p>
                  <p class="text-consoleTextDim">{{ selected.changed_by || "—" }}</p>
                </template>
                <template v-else>—</template>
              </dd>
            </div>
          </dl>
          <p v-if="!selected.reporting" class="text-consoleTextDim">This source currently reports no price. Disabling it does not remove any current price contribution.</p>
          </div>
        </div>
      </section>

      <section class="min-w-0 space-y-2" aria-labelledby="providers-heading">
        <h2 id="providers-heading" class="text-[15px] font-semibold">Providers</h2>
        <p class="text-xs text-consoleTextDim">Polling records include providers that have never returned a successful response.</p>
        <div class="overflow-x-auto rounded border border-consoleLine bg-consoleSurface">
          <table class="w-full text-left text-sm">
            <caption class="sr-only">Provider request times and failures</caption>
            <thead class="bg-consoleRaised">
              <tr><th>Provider</th><th>Last attempt</th><th>Last successful response</th><th>Next poll</th><th>Collection status</th></tr>
            </thead>
            <tbody class="divide-y divide-consoleLine">
              <tr v-for="provider in snapshot.providers" :id="`rate-provider-${provider.provider}`" :key="provider.provider" :class="{ 'bg-consoleSelected': selected?.provider === provider.provider }">
                <th scope="row">{{ provider.provider }}</th>
                <td class="font-mono text-consoleTextDim" :title="date(provider.last_attempt_at)">{{ tableDate(provider.last_attempt_at) }}</td>
                <td class="font-mono text-consoleTextDim" :title="date(provider.last_success_at)">{{ tableDate(provider.last_success_at, "None recorded") }}</td>
                <td class="font-mono text-consoleTextDim" :title="date(provider.next_poll_at)">{{ tableDate(provider.next_poll_at) }}</td>
                <td>
                  <span v-if="provider.last_error_code" class="text-consoleNegative">{{ provider.last_error_code }} · {{ provider.consecutive_failures }} consecutive {{ provider.consecutive_failures === 1 ? "failure" : "failures" }}<span v-if="!provider.last_success_at">. No successful response recorded.</span></span>
                  <span v-else>{{ provider.last_success_at ? "Last request succeeded" : "No successful response yet" }}</span>
                </td>
              </tr>
              <tr v-if="!snapshot.providers.length"><td colspan="5">No provider activity recorded yet.</td></tr>
            </tbody>
          </table>
        </div>
      </section>
      </div>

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
          <p class="text-consoleTextDim">
            Required, and recorded against your name in the console audit trail before the change is attempted.
          </p>
        </div>
      </Dialog>

      <section class="space-y-2" aria-labelledby="observations-heading">
        <h2 id="observations-heading" class="text-[15px] font-semibold">Source observations</h2>
        <p class="text-sm text-consoleTextDim">Receiving a response does not establish when its market price last changed. Observations can include excluded or stale sources.</p>
        <details v-for="rate in snapshot.data" :key="rate.coin_id" class="rounded border border-consoleLine bg-consoleSurface px-3 py-2">
          <summary class="cursor-pointer text-sm font-medium">{{ rate.coin_code.toUpperCase() }} · {{ rate.observations.length }} observations</summary>
          <ul class="mt-3 space-y-3 text-sm">
            <li v-for="observation in rate.observations" :key="observation.provider">
              <p>{{ observation.provider }} · {{ observation.instrument }} · <span class="console-figure" :title="formatAssetAmount(observation.price).exact">{{ formatAssetAmount(observation.price).text }}<span v-if="formatAssetAmount(observation.price).truncated" class="text-consoleWarning">…</span></span> {{ observation.quote_currency }}</p>
              <p class="text-consoleTextDim">Source time: {{ date(observation.source_updated_at, "Unknown") }} · Received: {{ date(observation.received_at) }}</p>
            </li>
          </ul>
          <p v-if="!rate.observations.length" class="mt-2 text-sm text-consoleTextDim">No observations yet.</p>
        </details>
      </section>
      <p v-if="usesCoinranking" class="text-sm text-consoleTextDim">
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
  type RateStatus,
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
const tableDate = (value: string | null, missing = "—") => {
  const at = new Date(value ?? "");
  return at.toDateString() === new Date(now.value).toDateString()
    ? at.toLocaleTimeString("en-GB", { hour12: false })
    : date(value, missing);
};
const rateClass: Record<RateStatus, string> = {
  fresh: "border-pillPositiveEdge bg-pillPositiveFill text-pillPositiveText",
  degraded: "border-pillWarningEdge bg-pillWarningFill text-pillWarningText",
  disputed: "border-pillWarningEdge bg-pillWarningFill text-pillWarningText",
  stale: "border-pillWarningEdge bg-pillWarningFill text-pillWarningText",
  unavailable: "border-pillNeutralEdge bg-pillNeutralFill text-pillNeutralText",
};

const sources = computed<SourceRow[]>(() => (snapshot.value ? sourceRows(snapshot.value) : []));
const grid = computed(() => sourceGrid(sources.value));
const silentProviders = computed(() => (snapshot.value?.providers ?? []).filter((provider) => {
  const mapped = sources.value.filter((source) => source.provider === provider.provider);
  return mapped.length > 0 && mapped.every((source) => source.reporting === null);
}));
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
  counting: "border border-consoleLineStrong text-consolePositive",
  silent: "border-2 border-dashed border-pillWarningEdge font-bold text-consoleWarning",
  excluded: "border-2 border-pillNegativeEdge bg-pillNegativeFill font-bold text-consoleText",
  unmapped: "border border-dotted border-consoleLineStrong text-consoleTextDim",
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
const selectedProvider = computed(() => snapshot.value?.providers.find((provider) => provider.provider === selected.value?.provider));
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
.rates-page { font-size: 13px; }
.rates-page :is(.text-sm, table) { font-size: 13px; }
.rates-controls { display: grid; gap: 24px; align-items: start; }
th, td { padding: 7px 12px; vertical-align: top; }
thead th { height: 32px; font-size: 11px; font-weight: 600; text-transform: uppercase; letter-spacing: 0.04em; }
tbody th { font-weight: 500; }
.rate-pill { display: inline-flex; align-items: center; height: 20px; padding: 0 9px; border-width: 1px; border-radius: 999px; font-size: 12px; font-weight: 500; }
th.grid-head, td.grid-head, td.grid-cell { padding: 4px 8px; vertical-align: middle; }
.rates-controls table { font-size: 12px; }
.rates-controls th, .rates-controls td { padding: 8px; }
.rates-controls th.grid-head, .rates-controls td.grid-cell { padding: 4px 6px; }
.rates-controls tr[id] { scroll-margin-top: 80px; }
.rates-page :deep(.afcl-button) { min-height: 32px; padding-top: 5px; padding-bottom: 5px; font-size: 13px; }
@media (min-width: 1280px) { .rates-controls { grid-template-columns: minmax(0, 1fr) minmax(0, 1fr); } }
</style>
