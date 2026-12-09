<template>
  <main class="console-page" :aria-busy="loading">
    <template v-if="!loading && !error">
      <LiveUpdates :topics="['sync']" @change="refresh('status')" />
      <LiveUpdates :topics="['payouts', 'balances']" @change="refresh('short')" />
    </template>
    <PageHeader title="Networks">
      <template v-if="mayAdd" #actions>
        <button
          ref="addButton"
          type="button"
          class="s-btn network-add"
          popovertarget="network-add"
          :aria-expanded="adding ? 'true' : 'false'"
          aria-controls="network-add"
        >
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
            <path d="M12 5v14M5 12h14" />
          </svg>
          Add
        </button>
      </template>
    </PageHeader>
    <!-- Outside the bar, so the bar keeps one button; in the top layer, so nothing clips it. An item opens its dialog and
         closes the list. -->
    <div
      v-if="mayAdd"
      id="network-add"
      ref="addList"
      popover
      class="s-pop network-add-list"
      @toggle="adding = $event.newState === 'open'"
      @click="chose"
    >
      <ul role="list" class="m-0 list-none p-0">
        <li><AddEVMChain :admin-user="user" /></li>
        <li><AddToken :admin-user="user" /></li>
      </ul>
    </div>
    <div class="console-stack">
      <p v-if="loading" role="status" class="s-card s-muted m-0 flex min-h-[72px] items-center px-4">Loading…</p>
      <div
        v-else-if="error"
        role="alert"
        class="s-card flex min-h-[72px] flex-wrap items-center gap-x-4 gap-y-2 px-4 py-3"
      >
        <p class="m-0 flex min-w-0 flex-[1_1_260px] items-center gap-3 font-semibold">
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
            class="flex-none"
          >
            <path d="M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM12 7.5v5.5M12 16.2v.2" />
          </svg>
          <span><span class="sr-only">Error: </span>Networks could not be read</span>
        </p>
        <button type="button" class="s-btn" @click="load">Try again</button>
      </div>
      <template v-else>
        <p
          v-for="(_, part) in warnings"
          :key="part"
          class="s-card m-0 flex min-h-[72px] items-center gap-3 px-4 py-3 font-semibold"
        >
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
            <path d="M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2" />
          </svg>
          <span><span class="sr-only">Warning: </span>{{ PARTIAL[part] }}</span>
        </p>
        <section aria-labelledby="networks-here" class="s-list network-card">
          <h2 id="networks-here" class="sr-only">{{ modeTitle }} networks</h2>
          <div role="table" aria-labelledby="networks-here" class="network-table">
            <div role="rowgroup">
              <div role="row" class="network-row network-head s-muted">
                <span role="columnheader" class="network-name">Network</span>
                <span role="columnheader">Status</span>
                <span role="columnheader">Confirmations</span>
                <span role="columnheader">Last scan</span>
              </div>
            </div>
            <div role="rowgroup">
              <div
                v-for="network in here"
                :key="network.id"
                role="row"
                class="network-row network-line"
                :class="{ 'network-linked': mayOpen }"
              >
                <span role="rowheader" class="network-name">
                  <a
                    v-if="mayOpen"
                    :href="`${CONSOLE_BASE_URL}/resource/blockchains/show/${encodeURIComponent(network.id)}`"
                    class="network-go"
                  >
                    <ChainDot :chain="network.name" /><span class="truncate">{{ titleOf(network) }}</span>
                  </a>
                  <span v-else class="network-go"
                    ><ChainDot :chain="network.name" /><span class="truncate">{{ titleOf(network) }}</span></span
                  >
                </span>
                <span
                  role="cell"
                  class="network-status flex items-center"
                  :title="String(checkpointOf(network)?.halt_reason ?? '')"
                >
                  <StatusMark
                    v-if="markOf(network)"
                    :tone="markOf(network)!.tone"
                    :word="markOf(network)!.word"
                    :quiet="markOf(network)!.quiet"
                    strong
                  />
                  <span v-else class="s-muted">—</span>
                </span>
                <span role="cell" class="s-num"
                  ><span class="network-label" aria-hidden="true">Confirmations</span
                  >{{ confirmationsText(rules[network.id]) }}</span
                >
                <span
                  role="cell"
                  class="s-num"
                  :title="formatConsoleDateTime(checkpointOf(network)?.last_successful_scan_at)"
                  ><span class="network-label" aria-hidden="true">Last scan</span>{{ lastScan(network) }}</span
                >
                <svg
                  v-if="mayOpen"
                  class="network-chevron"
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
                  <path d="M9.5 6l6 6-6 6" />
                </svg>
              </div>
            </div>
          </div>
          <p v-if="!here.length" class="s-muted m-0 px-4 py-4">No networks</p>
        </section>

        <div v-if="other.length" class="-mt-3 flex flex-col gap-3">
          <div>
            <button
              type="button"
              class="s-link"
              :aria-expanded="showOther ? 'true' : 'false'"
              aria-controls="networks-other"
              @click="showOther = !showOther"
            >
              <span>{{ showOther ? `Hide ${otherMode} networks` : `Show ${other.length} ${otherMode} networks` }}</span>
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
                <path :d="showOther ? 'M6 14.5l6-6 6 6' : 'M6 9.5l6 6 6-6'" />
              </svg>
            </button>
          </div>
          <!-- The other mode's networks are records only: nothing scans or sweeps them here. -->
          <section v-if="showOther" id="networks-other" aria-labelledby="networks-other-title" class="s-list">
            <h2 id="networks-other-title" class="s-list-title">{{ otherTitle }}</h2>
            <div role="table" aria-labelledby="networks-other-title">
              <div role="rowgroup" class="sr-only">
                <div role="row">
                  <span role="columnheader">Network</span><span role="columnheader">Status</span
                  ><span role="columnheader">Confirmations</span><span role="columnheader">Last scan</span>
                </div>
              </div>
              <div role="rowgroup">
                <div v-for="network in other" :key="network.id" role="row" class="network-row network-line">
                  <span role="rowheader" class="network-name network-go"
                    ><ChainDot :chain="network.name" /><span class="truncate">{{ titleOf(network) }}</span></span
                  >
                  <span role="cell" class="network-status flex items-center"
                    ><StatusMark icon="idle" word="Not running"
                  /></span>
                  <span role="cell" class="s-num"
                    ><span class="network-label" aria-hidden="true">Confirmations</span
                    >{{ confirmationsText(rules[network.id]) }}</span
                  >
                  <span role="cell" class="s-muted"
                    ><span class="network-label" aria-hidden="true">Last scan</span>—</span
                  >
                </div>
              </div>
            </div>
          </section>
        </div>
      </template>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import PageHeader from "../components/PageHeader.vue";
import AddEVMChain from "../components/AddEVMChain.vue";
import AddToken from "../components/AddToken.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import ChainDot from "../components/ChainDot.vue";
import StatusMark from "../components/StatusMark.vue";
import { can } from "../shared/can";
import { CONSOLE_BASE_URL } from "../shared/consoleUrl";
import { formatConsoleDateTime } from "../shared/consoleDate";
import { networkTitle } from "../shared/chainHue";
import { consoleCatalog } from "../lib/catalogData";
import { inDeploymentMode } from "../shared/networkMode";
import { resolveDeploymentMode, runtimeModeMeta } from "../shared/deploymentMode";
import { chainAge, chainTimestamp, networkStatus, type ChainRow, type ConfirmationRule } from "../lib/chainStatus";
import { confirmationsText, networkMark } from "../lib/networkPage";
import { consoleGet } from "../shared/api";
import type { Shortfall } from "../shared/treasuryReceive";

type Network = { id: string; name: string; network: string };
type Status = { checkpoints: ChainRow[]; history: ChainRow[] };

const PARTIAL: Record<string, string> = {
  status: "Status unavailable",
  rules: "Confirmations unavailable",
  short: "Payouts unavailable",
};

const core = useCoreStore();
const user = computed(() => core.adminUser);
const modeMeta = computed(() => runtimeModeMeta(core.config));
const mode = computed(() => resolveDeploymentMode(modeMeta.value));
const otherMode = computed(() => (mode.value === "mainnet" ? "testnet" : "mainnet"));
const modeTitle = computed(() => (mode.value === "mainnet" ? "Mainnet" : "Testnet"));
const otherTitle = computed(() => (mode.value === "mainnet" ? "Testnet" : "Mainnet"));
const mayOpen = computed(() => can(user.value, "blockchains:show"));
// The same gate each dialog keeps for itself: no Add without a door behind it.
const mayAdd = computed(() => can(user.value, "custom:blockchains.configure"));

const networks = ref<Network[]>([]);
const status = ref<Status | null>(null);
const rules = ref<Record<string, ConfirmationRule | null>>({});
const shortNetworks = ref<Set<string>>(new Set());
const loading = ref(true);
const error = ref(false);
const warnings = ref<Record<string, string>>({});
const showOther = ref(false);
const adding = ref(false);
const addButton = ref<HTMLButtonElement | null>(null);
const addList = ref<HTMLElement | null>(null);
const now = ref(Date.now());

const inMode = (network: Network) => inDeploymentMode(network.network, mode.value === "mainnet");
const titleOf = (network: Network) => networkTitle(network.name, network.network);
const byTitle = (a: Network, b: Network) => titleOf(a).localeCompare(titleOf(b), "en", { sensitivity: "base" });
const here = computed(() => networks.value.filter(inMode).sort(byTitle));
const other = computed(() => networks.value.filter((network) => !inMode(network)).sort(byTitle));
const rowOf = (rows: ChainRow[] | undefined, network: Network) => rows?.find((row) => row.blockchain_id === network.id);
const checkpointOf = (network: Network) => rowOf(status.value?.checkpoints, network);
const markOf = (network: Network) => {
  if (!status.value) return null;
  const history = rowOf(status.value.history, network);
  return networkMark(
    networkStatus(checkpointOf(network), history?.status, now.value, history?.failure_code),
    shortNetworks.value.has(network.id),
  );
};
const lastScan = (network: Network) => {
  const at = checkpointOf(network)?.last_successful_scan_at;
  return chainTimestamp(at) === null ? "—" : chainAge(at, now.value);
};

// The dialog takes focus from the Add button, so it returns there when the dialog closes.
function chose(event: MouseEvent) {
  if (!(event.target as HTMLElement).closest("button")) return;
  addButton.value?.focus();
  addList.value?.hidePopover();
}

async function loadNetworks() {
  const rows: Network[] = [];
  for (;;) {
    const answer = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: {
        source: "list",
        resourceId: "blockchains",
        limit: 100,
        offset: rows.length,
        filters: [],
        sort: [{ field: "name", direction: "asc" }],
      },
    });
    if (!answer || answer.error || !Array.isArray(answer.data))
      throw new Error(answer?.error || "Networks could not be read.");
    rows.push(...answer.data);
    if (answer.data.length < 100) return rows;
  }
}

// A signal re-reads only the part it moves; a part whose read fails keeps its last good answer and says so.
const parts: Record<string, () => unknown> = {
  status: () =>
    consoleGet<Status>("/networks/status").then((answer) => {
      status.value = answer;
      now.value = Date.now();
    }),
  rules: () =>
    can(user.value, "custom:reference.read") &&
    consoleCatalog(user.value).then((found) => {
      rules.value = Object.fromEntries(found.networks.map((row) => [row.id, row.confirmation]));
    }),
  // Short of a payout: what Home and the network page say too, read where the viewer may.
  short: () =>
    can(user.value, "withdrawals:list") &&
    can(user.value, "custom:balances.read") &&
    consoleGet<{ shortfalls?: Shortfall[] | null }>("/overview/attention").then((answer) => {
      shortNetworks.value = new Set((answer.shortfalls ?? []).map((item) => item.network_id));
    }),
};

async function refresh(part: string) {
  try {
    await parts[part]();
    delete warnings.value[part];
  } catch {
    warnings.value[part] = PARTIAL[part];
  }
}

async function load() {
  loading.value = true;
  error.value = false;
  try {
    networks.value = await loadNetworks();
  } catch {
    error.value = true;
    loading.value = false;
    return;
  }
  await Promise.all(Object.keys(parts).map((part) => refresh(part)));
  loading.value = false;
}

onMounted(load);
</script>

<style scoped>
/* The S table on the shared grid: the name over two tracks, status, confirmations, last scan, a chevron. */
.network-row {
  display: grid;
  grid-template-columns: minmax(0, 0.8fr) minmax(0, 1.2fr) minmax(0, 1.2fr) minmax(0, 1fr) minmax(0, 1fr) 16px;
  gap: 16px;
  align-items: center;
  padding: 0 16px;
}
.network-head {
  padding: 12px 16px 8px;
}
.network-line {
  position: relative;
  min-height: 52px;
  box-sizing: border-box;
  border-top: 1px solid #212b35;
}
.network-linked:hover {
  background: #1c242d;
}
.network-name {
  grid-column: span 2;
  min-width: 0;
}
.network-go {
  display: flex;
  align-items: center;
  gap: 12px;
  min-height: 44px;
  min-width: 0;
  color: #e9eef4;
  font-weight: 500;
  text-decoration: none;
}
/* The whole row opens the network. */
a.network-go::after {
  content: "";
  position: absolute;
  inset: 0;
}
.network-chevron {
  justify-self: end;
}
.network-label {
  display: none;
}
.network-add {
  anchor-name: --network-add;
}
.network-add-list {
  position-anchor: --network-add;
  position-area: block-end span-inline-start;
  position-try-fallbacks: flip-block;
  inset: auto;
  margin: 4px 0 0;
  min-width: 184px;
}
@supports not (anchor-name: --a) {
  .network-add-list {
    inset: calc(var(--console-plate, 0px) + 52px) 16px auto auto;
  }
}
@media (max-width: 1023px) {
  /* Rows take two lines: the name and status, then labelled values; the head stays for a screen reader. */
  .network-card {
    overflow: hidden;
  }
  .network-table {
    margin-top: -1px;
  }
  .network-head {
    position: absolute;
    width: 1px;
    height: 1px;
    margin: -1px;
    padding: 0;
    overflow: hidden;
    clip-path: inset(50%);
    white-space: nowrap;
  }
  .network-chevron {
    display: none;
  }
  .network-row.network-line {
    grid-template-columns: minmax(96px, 1fr) minmax(0, 1fr) minmax(0, 1fr);
    gap: 8px 12px;
    padding: 8px 16px 12px;
  }
  .network-status {
    justify-self: end;
  }
  .network-label {
    display: block;
    color: #9aa7b4;
  }
}
</style>
