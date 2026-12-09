<template>
  <main class="console-page">
    <LiveUpdates v-if="state === 'ready'" :topics="['prices']" @change="read(true)" />
    <PageHeader title="Prices">
      <template v-if="mayRead" #actions>
        <button type="button" class="s-btn" :disabled="reading" @click="read()">
          <svg
            width="16"
            height="16"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            stroke-width="2"
            stroke-linecap="round"
            stroke-linejoin="round"
            aria-hidden="true"
          >
            <path :d="ICONS.refresh" />
          </svg>
          Refresh
        </button>
      </template>
    </PageHeader>
    <div class="console-stack">
      <p v-if="!mayRead" class="s-muted m-0">Ask an administrator for access.</p>
      <p v-else-if="state === 'loading'" role="status" class="prices-state s-muted">Loading…</p>
      <div v-else-if="state === 'error' || !answer" role="alert" class="prices-state">
        <p class="prices-error">
          <svg
            width="20"
            height="20"
            viewBox="0 0 24 24"
            fill="none"
            stroke="#FF8A80"
            stroke-width="2"
            stroke-linecap="round"
            stroke-linejoin="round"
            aria-hidden="true"
          >
            <path :d="ICONS.failed" /></svg
          ><span><span class="sr-only">Error: </span>Prices could not be read</span>
        </p>
        <button type="button" class="s-btn" @click="read()">Try again</button>
      </div>
      <template v-else>
        <section v-if="!answer.collecting || excluded.length" aria-labelledby="prices-attention">
          <h2 id="prices-attention" class="sr-only">Needs attention</h2>
          <ul role="list" class="s-lines">
            <li v-if="!answer.collecting" class="s-line font-semibold">
              <svg
                width="20"
                height="20"
                viewBox="0 0 24 24"
                fill="none"
                stroke="#F2B45C"
                stroke-width="2"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
                class="flex-none"
              >
                <path :d="ICONS.warning" />
              </svg>
              <span><span class="sr-only">Warning: </span>Price collection is off</span>
            </li>
            <li v-for="(pair, index) in excluded" :key="`${pair.code}/${pair.provider}`" class="s-line">
              <button type="button" class="s-line-item prices-line" @click="show(pair)">
                <svg
                  width="20"
                  height="20"
                  viewBox="0 0 24 24"
                  fill="none"
                  stroke="#F2B45C"
                  stroke-width="2"
                  stroke-linecap="round"
                  stroke-linejoin="round"
                  aria-hidden="true"
                  class="flex-none"
                >
                  <path :d="ICONS.warning" />
                </svg>
                <span class="s-line-text">
                  <span class="s-what"><span class="sr-only">Warning: </span>{{ pair.what }}</span>
                  <span class="s-short"
                    >Not counting<svg
                      width="16"
                      height="16"
                      viewBox="0 0 24 24"
                      fill="none"
                      stroke="#9AA7B4"
                      stroke-width="2"
                      stroke-linecap="round"
                      stroke-linejoin="round"
                      aria-hidden="true"
                      class="flex-none"
                    >
                      <path :d="ICONS.chevron" /></svg
                  ></span>
                </span>
              </button>
              <button
                v-if="mayConfigure"
                type="button"
                class="s-btn"
                :class="{ 's-btn-primary': index === 0 }"
                :disabled="pending !== null"
                @click="setEnabled(pair.code, pair.provider, true, ENABLE_REASON)"
              >
                Enable<span class="sr-only"> {{ pair.what }}</span>
              </button>
              <p v-else class="s-muted m-0">Ask an admin to enable</p>
            </li>
          </ul>
        </section>

        <section aria-labelledby="prices-usd" class="s-card">
          <h2 id="prices-usd" class="sr-only">USD prices</h2>
          <div class="prices-scroll">
            <div role="table" aria-labelledby="prices-usd" class="prices-table">
              <div role="rowgroup">
                <div role="row" class="prices-grid prices-head">
                  <span role="columnheader">Asset</span>
                  <span role="columnheader">Status</span>
                  <span role="columnheader">Sources</span>
                  <span role="columnheader" class="s-end">Price</span>
                  <span role="columnheader" class="s-end">Updated</span>
                  <span aria-hidden="true"></span>
                </div>
              </div>
              <div role="rowgroup">
                <div v-for="row in prices" :key="row.code" role="row" class="prices-grid prices-prow">
                  <span role="rowheader" class="prices-pname">
                    <span class="font-semibold">{{ row.symbol }}</span>
                    <span class="prices-clip s-muted">{{ row.name }}</span>
                  </span>
                  <span role="cell" class="prices-wide flex items-center">
                    <StatusMark :tone="row.word ? 'warn' : 'ok'" :word="row.word" quiet="Fresh" />
                  </span>
                  <span role="cell" class="prices-psrc s-num"
                    ><span class="prices-lab" aria-hidden="true">Sources </span>{{ row.sources }}</span
                  >
                  <span
                    role="cell"
                    class="prices-amount"
                    :class="{ 's-muted': !row.exact }"
                    :title="row.exact || undefined"
                    >{{ row.price }}</span
                  >
                  <span role="cell" class="prices-when">{{ row.updated }}</span>
                  <span class="prices-wide" aria-hidden="true"></span>
                </div>
              </div>
            </div>
          </div>
          <p v-if="testnet" class="prices-foot">At mainnet prices</p>
        </section>

        <section v-if="selected" aria-labelledby="prices-sources" class="s-card prices-sources">
          <div class="prices-sources-head">
            <h2 id="prices-sources" class="s-list-title">Sources</h2>
            <Segmented :model-value="selected.code" label="Asset" :options="coinOptions" @update:model-value="pick" />
          </div>
          <p v-if="changeError" role="alert" class="prices-alert">{{ changeError }}</p>
          <div role="table" :aria-label="`${selected.symbol} sources`">
            <div role="rowgroup">
              <div role="row" class="prices-grid prices-shead">
                <span role="columnheader">Source</span>
                <span role="columnheader">Status</span>
                <span role="columnheader">Counts</span>
                <span role="columnheader" class="s-end">Price</span>
                <span role="columnheader" class="s-end">Updated</span>
                <span aria-hidden="true"></span>
              </div>
            </div>
            <div role="rowgroup">
              <template v-for="line in lines" :key="line.provider">
                <div role="row" class="prices-grid prices-srow">
                  <span role="rowheader" class="prices-sname">
                    <button
                      type="button"
                      class="prices-go"
                      :aria-expanded="isOpen(line) ? 'true' : 'false'"
                      :aria-controls="`source-${line.provider}`"
                      @click="toggle(line)"
                    >
                      {{ line.name }}
                    </button>
                  </span>
                  <span role="cell" class="prices-sst flex items-center">
                    <StatusMark v-bind="MARKS[line.mark]" />
                  </span>
                  <span role="cell" class="prices-ssw">
                    <button
                      v-if="mayConfigure && line.source"
                      type="button"
                      role="switch"
                      class="prices-switch"
                      :aria-checked="line.source.enabled ? 'true' : 'false'"
                      :aria-label="`Count ${line.name} for ${selected.symbol}`"
                      :disabled="pending !== null"
                      @click="flip(line)"
                    >
                      <span aria-hidden="true" class="prices-track" :class="{ 'prices-on': line.source.enabled }"
                        ><span class="prices-knob"></span
                      ></span>
                    </button>
                    <span v-else-if="line.source" class="s-muted">{{ line.source.enabled ? "On" : "Off" }}</span>
                  </span>
                  <span role="cell" class="prices-samount" :class="{ 's-muted': line.price === '—' }">{{
                    line.price
                  }}</span>
                  <span role="cell" class="prices-when prices-wide">{{ line.updated }}</span>
                  <svg
                    class="prices-wide prices-chevron"
                    width="16"
                    height="16"
                    viewBox="0 0 24 24"
                    fill="none"
                    stroke="#9AA7B4"
                    stroke-width="2"
                    stroke-linecap="round"
                    stroke-linejoin="round"
                    aria-hidden="true"
                  >
                    <path :d="isOpen(line) ? ICONS.up : ICONS.down" />
                  </svg>
                </div>
                <div v-if="isOpen(line)" role="row">
                  <div :id="`source-${line.provider}`" role="cell" class="prices-panel">
                    <div v-if="asking === line.provider" class="prices-ask">
                      <div class="prices-reason">
                        <label :for="`stop-${line.provider}`" class="prices-label">Reason to disable</label>
                        <input
                          :id="`stop-${line.provider}`"
                          v-model="reason"
                          type="text"
                          class="s-field"
                          maxlength="200"
                          placeholder="For the audit log"
                          autocomplete="off"
                        />
                      </div>
                      <button type="button" class="s-btn" @click="asking = ''">Cancel</button>
                      <button
                        type="button"
                        class="s-btn"
                        :disabled="!reason.trim() || pending !== null"
                        @click="setEnabled(selected.code, line.provider, false, reason.trim())"
                      >
                        Disable<span class="sr-only"> {{ line.name }}</span>
                      </button>
                    </div>
                    <dl class="prices-facts">
                      <div v-for="fact in line.facts" :key="fact.k" class="prices-fact">
                        <dt class="s-muted">{{ fact.k }}</dt>
                        <dd>{{ fact.v }}</dd>
                      </div>
                    </dl>
                  </div>
                </div>
              </template>
            </div>
          </div>
        </section>
      </template>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import LiveUpdates from "../components/LiveUpdates.vue";
import PageHeader from "../components/PageHeader.vue";
import Segmented from "../components/Segmented.vue";
import StatusMark from "../components/StatusMark.vue";
import { can } from "../shared/can";
import { resolveDeploymentMode, runtimeModeMeta } from "../shared/deploymentMode";
import {
  excludedPairs,
  priceRows,
  providerName,
  sourceLines,
  type Rate,
  type SourceLine,
  type SourceMark,
  type SourcesResponse,
} from "../shared/rates";
import { consoleGet, consolePost } from "../shared/api";

const ICONS = {
  refresh: "M20 11a8 8 0 0 0-14.6-3.5M4 4v4h4M4 13a8 8 0 0 0 14.6 3.5M20 20v-4h-4",
  failed: "M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM9 9l6 6M15 9l-6 6",
  warning: "M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2",
  chevron: "M9.5 6l6 6-6 6",
  down: "M6 9.5l6 6 6-6",
  up: "M6 14.5l6-6 6 6",
};
// A counting source is a grey check with no word; the rest say what they are.
const MARKS: Record<SourceMark, { tone: "ok" | "warn"; word?: string; icon?: "idle"; quiet?: string }> = {
  counting: { tone: "ok", quiet: "Counting" },
  excluded: { tone: "warn", word: "Excluded" },
  silent: { tone: "warn", word: "Silent" },
  none: { tone: "ok", word: "No market", icon: "idle" },
};
// The backend requires a reason for every change; enabling is the safe direction, so it asks for none.
const ENABLE_REASON = "operator review";

// A routed page gets no adminUser prop, so read the store; this only decides rendering, the routes enforce the keys.
const core = useCoreStore();
const mayRead = computed(() => can(core.adminUser, "custom:reference.read"));
const mayConfigure = computed(() => can(core.adminUser, "custom:rate_sources.configure"));
const testnet = computed(() => resolveDeploymentMode(runtimeModeMeta(core.config)) !== "mainnet");

const state = ref<"loading" | "error" | "ready">("loading");
const answer = ref<SourcesResponse | null>(null);
const rates = ref<Rate[]>([]);
const reading = ref(false);
const now = ref(Date.now());
const coin = ref("");
const openProvider = ref("");
const asking = ref("");
const reason = ref("");
const pending = ref<string | null>(null);
const changeError = ref("");

const prices = computed(() => (answer.value ? priceRows(answer.value, rates.value, now.value) : []));
const excluded = computed(() => (answer.value ? excludedPairs(answer.value) : []));
const coinOptions = computed(() => prices.value.map((row) => ({ id: row.code, label: row.symbol })));
const selected = computed(() => prices.value.find((row) => row.code === coin.value) ?? prices.value[0]);
const lines = computed(() =>
  answer.value && selected.value ? sourceLines(answer.value, selected.value.code, now.value) : [],
);

const isOpen = (line: SourceLine) => openProvider.value === line.provider || asking.value === line.provider;
function toggle(line: SourceLine) {
  openProvider.value = isOpen(line) ? "" : line.provider;
  asking.value = "";
}
function pick(code: string) {
  coin.value = code;
  openProvider.value = asking.value = "";
}
// An attention line opens its source under the asset it belongs to.
function show(pair: { code: string; provider: string }) {
  coin.value = pair.code;
  openProvider.value = pair.provider;
  asking.value = "";
}
// Enabling happens at once; disabling first asks for its reason in the row.
function flip(line: SourceLine) {
  if (!line.source || !selected.value) return;
  if (!line.source.enabled) {
    void setEnabled(selected.value.code, line.provider, true, ENABLE_REASON);
    return;
  }
  asking.value = asking.value === line.provider ? "" : line.provider;
  openProvider.value = line.provider;
  reason.value = "";
}

const get = <T,>(path: string) => consoleGet<T>(`/${path}`);

// quiet: a signal, which keeps the last good prices when the read fails. One asked for during a read runs after it.
let again = false;
async function read(quiet = false) {
  if (!mayRead.value) return;
  if (reading.value) {
    again = true;
    return;
  }
  reading.value = true;
  try {
    const [rateAnswer, sourceAnswer] = await Promise.all([
      get<{ data?: Rate[] }>("rates"),
      get<SourcesResponse>("rates/sources"),
    ]);
    if (!Array.isArray(rateAnswer.data) || !Array.isArray(sourceAnswer.coins) || !Array.isArray(sourceAnswer.sources))
      throw new Error("prices");
    rates.value = rateAnswer.data;
    answer.value = sourceAnswer;
    // The asset with a source to review comes first; a chosen one stays chosen.
    if (!sourceAnswer.coins.some((entry) => entry.code === coin.value))
      coin.value = excludedPairs(sourceAnswer)[0]?.code ?? "";
    state.value = "ready";
  } catch {
    if (!quiet || state.value !== "ready") state.value = "error";
  } finally {
    now.value = Date.now();
    reading.value = false;
  }
  if (again) {
    again = false;
    await read(true);
  }
}

// Never optimistic: the row shows what the backend holds after the change, read again.
async function setEnabled(code: string, provider: string, enabled: boolean, why: string) {
  if (pending.value !== null) return;
  pending.value = `${code}/${provider}`;
  changeError.value = "";
  try {
    await consolePost("/rates/sources", { coin_code: code, provider, enabled, reason: why });
    asking.value = "";
    reason.value = "";
  } catch (cause) {
    const symbol = answer.value?.coins.find((entry) => entry.code === code)?.symbol ?? code.toUpperCase();
    changeError.value = `${symbol} on ${providerName(provider)} is unchanged: ${cause instanceof Error ? cause.message : String(cause)}`;
  } finally {
    pending.value = null;
  }
  await read(true);
}

// Ages count up between signals.
let clock: ReturnType<typeof setInterval> | undefined;
onMounted(() => {
  void read();
  clock = setInterval(() => {
    now.value = Date.now();
  }, 1000);
});
onBeforeUnmount(() => clearInterval(clock));
</script>

<style scoped>
.prices-state {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 16px;
  min-height: 72px;
  box-sizing: border-box;
  margin: 0;
  padding: 12px 16px;
  border-radius: 10px;
  background: #151c23;
}
.prices-error {
  flex: 1 1 260px;
  min-width: 0;
  margin: 0;
  display: flex;
  align-items: center;
  gap: 12px;
  font-weight: 600;
}
.prices-error svg {
  flex: none;
}
/* An attention line's item is a button: it opens its source below. */
.prices-line {
  padding: 0;
  border: 0;
  background: transparent;
  font: inherit;
  text-align: left;
  cursor: pointer;
}
.prices-line:hover .s-what {
  text-decoration: underline;
}
.prices-line:focus-visible {
  outline-offset: -2px;
}

.prices-scroll {
  position: relative;
  overflow-x: auto;
}
.prices-table {
  min-width: 680px;
}
.prices-grid {
  display: grid;
  align-items: center;
  gap: 16px;
  grid-template-columns: minmax(0, 0.8fr) minmax(0, 1.2fr) minmax(0, 1.2fr) minmax(0, 1fr) minmax(0, 0.8fr) 16px;
}
.prices-head {
  padding: 12px 16px 8px;
  color: #9aa7b4;
}
.prices-prow {
  min-height: 52px;
  padding: 0 16px;
  box-sizing: border-box;
}
.prices-prow + .prices-prow {
  border-top: 1px solid #212b35;
}
.prices-pname {
  display: flex;
  align-items: baseline;
  gap: 8px;
  min-width: 0;
}
.prices-clip {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.prices-amount,
.prices-samount {
  text-align: right;
  font-weight: 600;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.prices-when {
  text-align: right;
  color: #9aa7b4;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.prices-lab {
  display: none;
}
.prices-foot {
  margin: 0;
  padding: 12px 16px;
  border-top: 1px solid #212b35;
  color: #9aa7b4;
}

.prices-sources {
  padding-bottom: 8px;
}
.prices-sources-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px 16px;
  padding: 12px 16px;
}
.prices-sources-head .s-list-title {
  padding: 0;
}
.prices-alert {
  margin: 0;
  padding: 0 16px 12px;
  color: #ff8a80;
}
.prices-shead {
  padding: 0 16px 8px;
  color: #9aa7b4;
}
.prices-srow {
  position: relative;
  min-height: 52px;
  padding: 0 16px;
  box-sizing: border-box;
  border-top: 1px solid #212b35;
}
.prices-srow:hover {
  background: #1c242d;
}
.prices-sname {
  display: flex;
  min-width: 0;
}
/* The row's name is its button; the click area is the whole row, and the switch sits above it. */
.prices-go {
  display: inline-flex;
  align-items: center;
  min-width: 44px;
  max-width: 100%;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: #e9eef4;
  font: inherit;
  font-weight: 500;
  text-align: left;
  cursor: pointer;
}
.prices-go::after {
  content: "";
  position: absolute;
  inset: 0;
}
.prices-ssw {
  display: flex;
  align-items: center;
  min-height: 44px;
}
.prices-switch {
  position: relative;
  z-index: 1;
  display: inline-flex;
  align-items: center;
  flex: none;
  width: 52px;
  height: 44px;
  padding: 0;
  border: 0;
  border-radius: 8px;
  background: transparent;
  cursor: pointer;
}
.prices-switch:disabled {
  cursor: default;
  opacity: 0.6;
}
/* The switch says its state by where the knob sits and by its fill, not by a hue. */
.prices-track {
  display: block;
  box-sizing: border-box;
  width: 36px;
  height: 20px;
  padding: 2px;
  border: 1px solid #6b7785;
  border-radius: 10px;
  background: transparent;
}
.prices-knob {
  display: block;
  width: 14px;
  height: 14px;
  border-radius: 50%;
  background: #9aa7b4;
}
.prices-on {
  border-color: #9aa7b4;
  background: #9aa7b4;
}
.prices-on .prices-knob {
  margin-left: 16px;
  background: #0e1318;
}
.prices-chevron {
  justify-self: end;
}
.prices-panel {
  display: flex;
  flex-direction: column;
  gap: 16px;
  padding: 4px 16px 16px;
}
.prices-ask {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-end;
  gap: 8px;
}
.prices-reason {
  flex: 1 1 240px;
  min-width: 0;
  max-width: 480px;
}
.prices-reason .s-field::placeholder {
  color: #9aa7b4;
  opacity: 1;
}
.prices-label {
  display: block;
  margin: 0 0 4px;
  color: #9aa7b4;
}
.prices-facts {
  margin: 0;
  display: flex;
  flex-wrap: wrap;
  gap: 16px 24px;
}
.prices-fact {
  flex: 0 1 160px;
  min-width: 0;
}
.prices-fact dd {
  margin: 0;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
  overflow-wrap: anywhere;
}

@media (max-width: 819px) {
  /* Rows take two lines; the heads, the status and the ages go, and the sources' count says what it is. */
  .prices-table {
    min-width: 0;
  }
  .prices-head,
  .prices-shead,
  .prices-wide {
    display: none;
  }
  .prices-prow.prices-grid {
    grid-template-columns: minmax(0, 1fr) auto;
    gap: 2px 12px;
    padding: 10px 16px;
  }
  .prices-pname {
    grid-area: 1 / 1;
  }
  .prices-psrc {
    grid-area: 2 / 1;
  }
  .prices-amount {
    grid-area: 1 / 2;
  }
  .prices-prow .prices-when {
    grid-area: 2 / 2;
  }
  .prices-lab {
    display: inline;
    color: #9aa7b4;
  }
  .prices-srow.prices-grid {
    grid-template-columns: minmax(0, 1fr) auto;
    gap: 0 12px;
    padding: 4px 16px;
  }
  .prices-sname {
    grid-area: 1 / 1;
  }
  .prices-sst {
    grid-area: 2 / 1;
  }
  .prices-samount {
    grid-area: 1 / 2;
  }
  .prices-ssw {
    grid-area: 2 / 2;
    justify-content: flex-end;
  }
}
</style>
