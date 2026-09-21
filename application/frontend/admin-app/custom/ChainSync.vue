<template>
  <section class="p-6 text-consoleText" :aria-busy="loading">
    <header class="mb-4 flex flex-wrap items-end justify-between gap-4">
      <div>
        <h1 class="text-[20px] font-semibold tracking-[-0.01em]">Chain sync</h1>
        <p class="mt-1 text-[13px] text-consoleTextDim">One row per scanner, ordered by stream so each chain keeps its place on every load. Colour appears only where an operator is needed.</p>
      </div>
      <button v-if="allowed('chain_sync_checkpoints:list')" type="button" class="inline-flex h-8 items-center gap-2 rounded border border-consoleFieldEdge px-3 text-[13px] font-medium hover:bg-consoleRaised disabled:opacity-50" :disabled="loading" @click="refresh">
        <svg width="16" height="16" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" aria-hidden="true"><path d="M13.4 8a5.4 5.4 0 1 1-1.6-3.8M13.6 2.6v3.2h-3.2" /></svg>{{ loading ? 'Refreshing…' : 'Refresh scanner data' }}
      </button>
    </header>
    <div v-if="selectedNetworkId !== undefined" class="mb-4 flex flex-wrap items-center gap-3 rounded border border-consoleLineStrong bg-consoleSurface px-3 py-2 text-[13px]">
      <span v-if="selectedNetworkId !== null">Network: <strong class="font-medium">{{ selectedNetworkLabel }}</strong></span>
      <span v-else role="alert" class="text-consoleWarning">The network filter is invalid.<template v-if="allowed('chain_sync_checkpoints:filter')"> Clear it to see all scanners.</template></span>
      <button v-if="allowed('chain_sync_checkpoints:filter')" type="button" class="ml-auto inline-flex min-h-8 items-center rounded border border-consoleFieldEdge px-3 text-xs font-medium hover:bg-consoleRaised" @click="clearNetworkFilter">Clear filter</button>
    </div>
    <p v-if="!allowed('chain_sync_checkpoints:list')" class="text-sm text-consoleTextDim">Your role cannot read scanner checkpoints.</p>
    <p v-if="error" role="alert" class="mb-4 rounded border border-pillNegativeEdge p-3 text-sm text-consoleNegative">{{ error }}<span v-if="loadedAt"> Displayed checkpoints are from the last successful refresh.</span></p>
    <p v-if="nameWarning" role="status" class="mb-3 text-[13px] text-consoleWarning">{{ nameWarning }}</p>
    <p v-if="!cards.length && selectedNetworkId !== null && allowed('chain_sync_checkpoints:list')" role="status" class="rounded-md border border-consoleLine bg-consoleSurface p-5 text-sm text-consoleTextDim">{{ loading ? 'Reading scanner checkpoints…' : selectedNetworkId ? 'No scanner checkpoints have been recorded for this network.' : 'No scanner checkpoints have been recorded on this deployment.' }}</p>

    <template v-if="cards.length">
      <div class="mb-3 flex flex-wrap items-center gap-3 rounded-md border px-3 py-3 text-[13px]" :class="attention.length ? 'border-pillNegativeEdge border-l-[3px] border-l-consoleNegative bg-pillNegativeFill' : 'border-consoleLine bg-consoleSurface'">
        <div class="min-w-0 flex-1">
          <p><strong class="font-semibold">{{ summary }}</strong><span v-if="scanningCount && attention.length" class="text-consoleTextDim"> {{ scanningCount }} {{ scanningCount === 1 ? 'scanner has' : 'scanners have' }} a recent successful scan.</span></p>
          <p class="console-figure mt-1 text-xs text-consoleTextDim">Read {{ formatConsoleDateTime(loadedAt) }} · {{ unansweredCount ? `${unansweredCount} node heads: no answer` : 'All node heads observed within 60 s' }} · refreshes every 30 s.</p>
        </div>
        <a v-if="attention.length" :href="`#scanner-${attention[0].id}`" class="inline-flex min-h-7 items-center rounded border border-consoleFieldEdge px-3 text-xs font-medium hover:bg-consoleRaised">Jump to {{ attention[0].name }}</a>
      </div>

      <article v-for="card in cards" :id="`scanner-${card.id}`" :key="card.id" class="mb-3 scroll-mt-4 rounded-md border px-[18px] py-3.5" :class="card.state === 'Halted' ? 'border-pillNegativeEdge border-l-[3px] border-l-consoleNegative bg-consoleSurface' : card.state === 'Stalled' ? 'border-pillWarningEdge border-l-[3px] border-l-consoleWarning bg-consoleSurface' : 'border-consoleLine bg-consoleSurface'" :aria-labelledby="`scanner-title-${card.id}`">
        <header class="flex flex-wrap items-center gap-x-3 gap-y-2">
          <span class="h-2.5 w-2.5 shrink-0 rounded-[3px] bg-current" :class="chainHue(card.identity)" aria-hidden="true"></span>
          <h2 :id="`scanner-title-${card.id}`" class="text-[15px] font-semibold"><a v-if="allowed('blockchains:show') && card.network" :href="recordHref('blockchains', card.network.id)" class="hover:text-consoleLink">{{ card.name }}</a><span v-else>{{ card.name }}</span></h2>
          <span class="console-figure text-xs text-consoleTextFaint">{{ card.row.stream }}</span>
          <span class="flex-1"></span>
          <span class="inline-flex h-[22px] items-center gap-1.5 rounded-full border px-2 text-xs font-semibold" :class="TONES[card.tone].pill"><span class="h-[5px] w-[5px] rounded-full" :class="card.state === 'Scanning' ? TONES.positive.dot : TONES[card.tone].dot"></span>{{ card.state }}</span>
          <span class="console-figure text-xs" :class="card.state === 'Halted' ? 'text-consoleNegative' : 'text-consoleTextDim'" :title="formatConsoleDateTime(card.row.halted_at || card.row.last_successful_scan_at)">{{ card.state === 'Halted' ? `stopped ${chainAge(card.row.halted_at, now)}` : card.state === 'Waiting' ? 'no successful scan yet' : `last successful scan ${chainAge(card.row.last_successful_scan_at, now)}` }}</span>
          <a v-if="allowed('chain_sync_checkpoints:show') && card.state !== 'Halted'" :href="recordHref('chain_sync_checkpoints', card.id)" class="inline-flex min-h-7 items-center text-xs text-consoleLink underline underline-offset-4">Open checkpoint</a>
        </header>

        <div v-if="card.state === 'Halted'" class="mt-3 rounded-md border border-pillNegativeEdge bg-pillNegativeFill px-3.5 py-3">
          <h3 class="text-xs font-semibold uppercase tracking-[0.06em] text-consoleNegative">Why it stopped</h3>
          <p class="mt-1.5 break-words text-[15px] font-semibold leading-[1.4]">{{ card.row.last_error || card.row.halt_reason || 'The scanner has recorded a halt.' }}</p>
          <p class="mt-2 text-[13px] leading-[1.55] text-consoleTextDim">This stream is halted at {{ card.protocol === 'xrpl' ? 'ledger' : 'block' }} <span class="console-figure text-consoleText">{{ chainPosition(card.row.next_position) }}</span>. Inspect the checkpoint and resolve the recorded cause before resuming the scanner.</p>
          <div class="mt-3 flex flex-wrap items-center gap-2.5">
            <a v-if="allowed('chain_sync_checkpoints:show')" :href="recordHref('chain_sync_checkpoints', card.id)" class="inline-flex h-8 items-center rounded border border-consoleLink bg-consoleLink px-3 text-[13px] font-semibold text-consoleShell">Open checkpoint</a>
            <button v-if="card.row.last_error" type="button" class="h-8 rounded border border-consoleFieldEdge px-3 text-[13px] font-medium hover:bg-consoleRaised" @click="copyError(card)">{{ copied === card.id ? 'Copied' : 'Copy the raw error' }}</button>
            <span class="console-figure break-all text-xs text-consoleTextFaint">halt_reason · {{ card.row.halt_reason || 'not recorded' }}</span>
          </div>
        </div>
        <p v-else-if="card.state === 'Stalled'" class="mt-3 text-[13px] text-consoleWarning">{{ card.row.scanner_stale ? 'The scanner reports a stale checkpoint.' : 'No successful scan in the last five minutes.' }} Check the node connection and scanner process.<span v-if="card.row.last_error" class="ml-1 break-words">{{ card.row.last_error }}</span></p>

        <dl class="mt-3 grid grid-cols-2 gap-2.5 md:grid-cols-4 xl:grid-cols-5">
          <div class="rounded border border-consoleLine bg-consolePage px-3 py-2"><dt class="text-xs font-medium uppercase tracking-[0.06em] text-consoleTextDim">{{ card.protocol === 'xrpl' ? 'Ledgers behind' : 'Blocks behind' }}</dt><dd class="console-figure mt-1 text-lg font-semibold" :class="card.state === 'Halted' ? 'text-consoleNegative' : ''">{{ card.headFresh ? chainPosition(card.row.scanner_lag) : 'no answer' }}</dd></div>
          <div class="rounded border border-consoleLine bg-consolePage px-3 py-2"><dt class="text-xs font-medium uppercase tracking-[0.06em] text-consoleTextDim">Chain head</dt><dd class="console-figure mt-1 text-lg font-semibold">{{ card.headFresh ? chainPosition(card.row.observed_position) : 'no answer' }}</dd></div>
          <div class="rounded border border-consoleLine bg-consolePage px-3 py-2"><dt class="text-xs font-medium uppercase tracking-[0.06em] text-consoleTextDim">{{ card.state === 'Halted' ? 'Stopped at' : card.protocol === 'xrpl' ? 'Next ledger' : 'Next block' }}</dt><dd class="console-figure mt-1 text-lg font-semibold">{{ chainPosition(card.row.next_position) }}</dd></div>
          <div class="rounded border border-consoleLine bg-consolePage px-3 py-2"><dt class="text-xs font-medium uppercase tracking-[0.06em] text-consoleTextDim">{{ card.state === 'Halted' ? 'Last imported' : 'Safe block' }}</dt><dd class="console-figure mt-1 text-lg font-semibold">{{ card.state === 'Halted' ? card.row.last_successful_scan_at ? previousChainPosition(card.row.next_position) : '—' : card.headFresh ? chainPosition(card.row.safe_position) : 'no answer' }}</dd></div>
          <div class="col-span-2 rounded border border-consoleLine bg-consolePage px-3 py-2 md:col-span-4 xl:col-span-1">
            <template v-if="card.state === 'Halted'"><dt class="text-xs font-medium uppercase tracking-[0.06em] text-consoleTextDim">Lease</dt><dd class="mt-1 text-[13px]"><template v-if="card.row.lease_owner"><span class="break-all">{{ card.row.lease_owner }}</span><span class="mt-1 block text-xs text-consoleTextDim">{{ leaseText(card.row) }}</span></template><template v-else>No lease owner</template></dd></template>
            <template v-else><dt class="text-xs font-medium uppercase tracking-[0.06em] text-consoleTextDim">Finalized</dt><dd class="mt-1" :class="card.row.finalized_position !== null && card.row.finalized_position !== undefined ? 'console-figure text-lg font-semibold' : 'text-[13px]'"><template v-if="card.row.finalized_position !== null && card.row.finalized_position !== undefined">{{ card.headFresh ? chainPosition(card.row.finalized_position) : 'no answer' }}</template><template v-else-if="card.protocol === 'bitcoin'">Not applicable <span class="text-consoleTextDim">— Bitcoin uses confirmation depth.</span></template><span v-else class="text-consoleTextDim">Not reported</span></dd></template>
          </div>
        </dl>
        <p class="console-figure mt-2 text-xs text-consoleTextFaint" :title="formatConsoleDateTime(card.row.node_heads_observed_at)">Node heads observed {{ chainAge(card.row.node_heads_observed_at, now) }}<template v-if="!card.headFresh"> · no answer: an observation within 60 s is required</template>.</p>
      </article>
      <footer class="mt-5 flex flex-wrap items-center gap-x-5 gap-y-3 border-t border-consoleLine py-4 text-xs text-consoleTextDim">
        <span class="font-semibold text-consoleText">Scanner states</span>
        <span><strong class="font-medium text-consoleText">Scanning</strong> · recent successful scan</span>
        <span><strong class="font-medium text-consoleWarning">Stalled</strong> · stale or no successful scan for 5 minutes</span>
        <span><strong class="font-medium text-consoleNegative">Halted</strong> · stopped, waiting for an operator</span>
        <span v-if="cards.some(card => card.state === 'Waiting')"><strong class="font-medium text-consoleText">Waiting</strong> · no successful scan yet</span>
        <span class="ml-auto">A healthy chain is quiet by design.</span>
      </footer>
    </template>
    <p v-if="copyMessage" role="status" class="mt-2 text-sm text-consoleTextDim">{{ copyMessage }}</p>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import { can } from "./can";
import { chainHue } from "./chainHue";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { formatConsoleDateTime } from "./consoleDate";
import { TONES, type ConsoleTone } from "./consoleTone";
import { chainAge, chainFilterId, chainHeadFresh, chainPosition, chainRecordId, chainScannerState, chainTimestamp, previousChainPosition, type ChainRow } from "./chainStatus";

const core = useCoreStore();
const route = useRoute();
const router = useRouter();
const allowed = (permission: string) => can(core.adminUser, permission);
const checkpoints = ref<ChainRow[]>([]);
const networks = ref<ChainRow[]>([]);
const loading = ref(false);
const loadedAt = ref("");
const error = ref("");
const nameWarning = ref("");
const now = ref(Date.now());
const copied = ref("");
const copyMessage = ref("");
const recordHref = (resource: string, id: unknown) => `${CONSOLE_BASE_URL}/resource/${resource}/show/${encodeURIComponent(String(id))}`;
const selectedNetworkId = computed(() => chainFilterId(route.query.filter__blockchain_id__eq));
const selectedNetworkLabel = computed(() => {
  const network = networks.value.find(row => row.id === selectedNetworkId.value);
  return network ? `${network.name} ${String(network.network).toLowerCase()}` : selectedNetworkId.value;
});
function clearNetworkFilter() {
  const query = { ...route.query };
  delete query.filter__blockchain_id__eq;
  void router.replace({ query, hash: route.hash });
}

const cards = computed(() => checkpoints.value.filter(row => selectedNetworkId.value === undefined || chainRecordId(row.blockchain_id) === selectedNetworkId.value).map(row => {
  const network = networks.value.find(network => network.id === chainRecordId(row.blockchain_id));
  const protocol = String(row.stream).split(":")[1];
  const state = chainScannerState(row, now.value);
  const tone: ConsoleTone = state === "Halted" ? "negative" : state === "Stalled" || state === "Waiting" ? "warning" : "neutral";
  return { id: String(row.id), row, network, protocol, identity: network?.name || protocol, state, tone,
    name: network ? `${network.name} ${String(network.network).toLowerCase()}` : `${protocol || 'Unknown'} · ${chainRecordId(row.blockchain_id)}`,
    headFresh: chainHeadFresh(row, now.value),
  };
}).sort((a, b) => String(a.row.stream).localeCompare(String(b.row.stream)) || a.name.localeCompare(b.name)));
const attention = computed(() => cards.value.filter(card => card.state === "Halted" || card.state === "Stalled"));
const scanningCount = computed(() => cards.value.filter(card => card.state === "Scanning").length);
const unansweredCount = computed(() => cards.value.filter(card => !card.headFresh).length);
const summary = computed(() => {
  const halted = cards.value.filter(card => card.state === "Halted");
  const stalled = cards.value.filter(card => card.state === "Stalled");
  if (halted.length || stalled.length) return [halted.length ? `${halted.map(card => card.name).join(', ')} ${halted.length === 1 ? 'is' : 'are'} halted` : '', stalled.length ? `${stalled.map(card => card.name).join(', ')} ${stalled.length === 1 ? 'is' : 'are'} stalled` : ''].filter(Boolean).join('; ') + '.';
  if (unansweredCount.value) return `${unansweredCount.value} ${unansweredCount.value === 1 ? 'scanner has' : 'scanners have'} no recent node-head observation.`;
  return `${scanningCount.value} ${scanningCount.value === 1 ? 'scanner has' : 'scanners have'} a recent successful scan.`;
});
function leaseText(row: ChainRow): string {
  const expiry = chainTimestamp(row.lease_expires_at);
  if (expiry === null) return "Expiry not recorded";
  return expiry <= now.value ? `Expired ${chainAge(row.lease_expires_at, now.value)}` : `Expires ${formatConsoleDateTime(row.lease_expires_at)}`;
}

async function readRows(resourceId: string, field: string): Promise<ChainRow[]> {
  const rows: ChainRow[] = [];
  for (;;) {
    const answer = await callAdminForthApi({ path: "/get_resource_data", method: "POST", body: { source: "list", resourceId, limit: 200, offset: rows.length, sort: [{ field, direction: "asc" }] } });
    if (!answer || answer.error || !Array.isArray(answer.data)) throw new Error(`${resourceId} unavailable`);
    rows.push(...answer.data);
    if (answer.data.length < 200 || (typeof answer.total === "number" && rows.length >= answer.total)) return rows;
  }
}

async function refresh() {
  if (loading.value || !allowed("chain_sync_checkpoints:list")) return;
  loading.value = true;
  error.value = "";
  try {
    const [points, names] = await Promise.allSettled([readRows("chain_sync_checkpoints", "stream"), allowed("blockchains:list") ? readRows("blockchains", "name") : Promise.resolve([])]);
    if (points.status === "rejected") throw points.reason;
    checkpoints.value = points.value;
    networks.value = names.status === "fulfilled" ? names.value : [];
    nameWarning.value = names.status === "rejected" ? "Network names could not be read; scanners are identified by their network IDs." : "";
    loadedAt.value = new Date().toISOString();
  } catch {
    error.value = "Scanner checkpoints could not be refreshed.";
  } finally {
    loading.value = false;
  }
}

async function copyError(card: { id: string; row: ChainRow }) {
  try {
    await navigator.clipboard.writeText(String(card.row.last_error));
    copied.value = card.id;
    copyMessage.value = "Raw scanner error copied.";
  } catch {
    copied.value = "";
    copyMessage.value = "The clipboard is unavailable. Select and copy the error text above.";
  }
}

let refreshTimer: ReturnType<typeof setInterval>;
let clockTimer: ReturnType<typeof setInterval>;
onMounted(() => { void refresh(); refreshTimer = setInterval(refresh, 30_000); clockTimer = setInterval(() => { now.value = Date.now(); }, 1_000); });
onBeforeUnmount(() => { clearInterval(refreshTimer); clearInterval(clockTimer); });
</script>
