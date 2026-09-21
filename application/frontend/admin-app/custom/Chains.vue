<template>
  <section class="p-6 text-consoleText" :aria-busy="loading">
    <header class="mb-4 flex flex-wrap items-end justify-between gap-4">
      <div class="max-w-[88ch]">
        <h1 class="text-[20px] font-semibold tracking-[-0.01em]">Chains</h1>
        <p class="mt-1 text-[13px] leading-[1.5] text-consoleTextDim">Blockchain families this deployment can compose. Chain enabled gates whether the family may compose at all — a network still needs its own scanner, policy and sweep lane before it can pay a customer out.</p>
      </div>
      <a v-if="allowed('blockchains:list')" :href="`${CONSOLE_BASE_URL}/resource/blockchains`" class="inline-flex h-8 items-center gap-2 rounded border border-consoleLineLoud bg-consoleRaised px-3 text-[13px] font-medium hover:border-consoleFieldEdge">Open Blockchains <span aria-hidden="true">→</span></a>
    </header>

    <p v-if="!allowed('chains:list')" class="text-sm text-consoleTextDim">Your role cannot read the chain catalogue.</p>
    <p v-if="error" role="alert" class="mb-4 rounded border border-pillNegativeEdge p-3 text-sm text-consoleNegative">{{ error }}<span v-if="loadedAt"> The catalogue below is from the last successful refresh.</span></p>
    <p v-if="warnings.length" role="status" class="mb-4 text-[13px] text-consoleWarning">{{ warnings.join(' ') }}</p>
    <div v-if="attention.length" class="mb-3 flex flex-wrap items-center gap-3 rounded-md border border-pillNegativeEdge border-l-[3px] border-l-consoleNegative bg-pillNegativeFill px-3 py-2.5 text-[13px]">
      <div class="min-w-0 flex-1"><strong class="font-semibold">{{ attention.length }} {{ attention.length === 1 ? 'network needs' : 'networks need' }} attention.</strong> <span class="text-consoleTextDim">{{ attention.map(row => `${row.name}: ${row.state.toLowerCase()}`).join('; ') }}.</span></div>
      <a :href="`${CONSOLE_BASE_URL}/resource/chain_sync_checkpoints`" class="text-consoleLink underline underline-offset-4">Open Chain Sync</a>
    </div>

    <div v-if="allowed('chains:list')" class="overflow-hidden rounded-md border border-consoleLineStrong bg-consoleSurface">
      <div class="flex min-h-11 flex-wrap items-center gap-3 border-b border-consoleLine px-4 py-2">
        <span class="text-xs font-semibold uppercase tracking-[0.06em] text-consoleTextFaint">{{ families.length }} families · {{ networkCount }} networks<span v-if="checkpointsAvailable"> · {{ composedCount }} with scanners</span></span>
        <span class="flex-1"></span>
        <label v-if="allowed('chains:filter')" for="chains-filter" class="text-xs text-consoleTextDim">Show</label>
        <select v-if="allowed('chains:filter')" id="chains-filter" v-model="filter" class="h-8 rounded border border-consoleFieldEdge bg-consoleRaised px-2 text-[13px]">
          <option value="all">All families</option>
          <option value="enabled">Enabled only</option>
          <option v-if="checkpointsAvailable" value="composed">Composed networks only</option>
        </select>
        <button type="button" :disabled="loading" class="h-8 rounded border border-consoleLineLoud bg-consoleRaised px-3 text-[13px] font-medium hover:border-consoleFieldEdge disabled:opacity-50" @click="refresh">{{ loading ? 'Refreshing…' : 'Refresh reference data' }}</button>
      </div>
      <div class="overflow-x-auto">
        <table class="w-full min-w-[770px] border-collapse text-[13px]">
          <caption class="sr-only">Blockchain families and their networks, scanner state, confirmation policy and observed head.</caption>
          <thead class="bg-consoleRaised text-xs uppercase tracking-[0.04em] text-consoleTextDim">
            <tr>
              <th scope="col" :aria-sort="descending ? 'descending' : 'ascending'" class="px-3 text-left"><button type="button" class="flex h-9 items-center gap-2 font-semibold" @click="descending = !descending">Chain / network <span class="text-consoleLink" aria-hidden="true">{{ descending ? '↓' : '↑' }}</span></button></th>
              <th scope="col" class="px-3 py-2 text-left font-semibold">State</th>
              <th scope="col" class="px-3 py-2 text-left font-semibold">Network mode</th>
              <th scope="col" class="px-3 py-2 text-right font-semibold">Confirmations</th>
              <th scope="col" class="px-3 py-2 text-right font-semibold">Head block</th>
              <th scope="col" class="px-3 py-2 text-right font-semibold">Last scan</th>
            </tr>
          </thead>
          <tbody v-for="family in visibleFamilies" :key="String(family.id)">
            <tr class="border-y border-consoleLineStrong bg-consolePage">
              <th scope="rowgroup" colspan="6" class="px-3 py-2 text-left font-normal">
                <span class="flex items-center gap-3">
                  <img v-if="logo(family)" :src="logo(family)" alt="" class="h-[22px] w-[22px] shrink-0 object-contain" @error="failedLogos.add(String(family.id))" />
                  <span v-else class="flex h-[22px] w-[22px] shrink-0 items-center justify-center rounded-full bg-consoleRaised text-xs font-bold" :class="chainHue(String(family.name))" aria-hidden="true">{{ String(family.name).slice(0, 1) }}</span>
                  <a v-if="allowed('chains:show')" :href="recordHref('chains', family.id)" class="text-sm font-semibold hover:text-consoleLink">{{ family.name }}</a>
                  <span v-else class="text-sm font-semibold">{{ family.name }}</span>
                  <span class="console-figure text-xs text-consoleTextFaint">{{ family.code }}</span>
                  <span class="border-l border-consoleLineStrong pl-3 text-xs text-consoleTextDim">native <span class="console-figure text-consoleText">{{ family.symbol }}</span></span>
                  <span class="flex-1"></span>
                  <span class="text-xs text-consoleTextDim">{{ family.networks.length }} networks<span v-if="checkpointsAvailable"> · {{ family.networks.filter(n => n.state === 'Live').length }} live</span></span>
                  <span class="text-xs text-consoleTextFaint">Chain enabled</span>
                  <span class="inline-flex h-[22px] items-center gap-1.5 whitespace-nowrap rounded-full border px-2 text-xs font-medium" :class="TONES[family.is_active ? 'positive' : 'neutral'].pill"><span class="h-[5px] w-[5px] rounded-full" :class="TONES[family.is_active ? 'positive' : 'neutral'].dot"></span>{{ family.is_active ? 'Active' : 'Off' }}</span>
                </span>
              </th>
            </tr>
            <tr v-for="network in family.networks" :key="String(network.id)" class="border-b border-consoleLine hover:bg-consoleRaised">
              <td class="py-2 pl-[46px] pr-3">
                <a v-if="allowed('blockchains:show')" :href="recordHref('blockchains', network.id)" class="border-b border-consoleLineLoud pb-0.5 hover:text-consoleLink">{{ networkLabel(network.network) }} <span class="console-figure ml-1.5 text-xs text-consoleTextFaint">{{ String(network.network).toLowerCase() }}</span></a>
                <span v-else>{{ networkLabel(network.network) }}</span>
              </td>
              <td class="px-3 py-2"><span class="inline-flex h-[22px] items-center gap-1.5 whitespace-nowrap rounded-full border px-2 text-xs font-medium" :class="TONES[network.tone].pill"><span class="h-[5px] w-[5px] rounded-full" :class="TONES[network.tone].dot"></span>{{ network.state }}</span></td>
              <td class="px-3 py-2"><span class="inline-flex h-[22px] items-center rounded-full border px-2 text-xs font-medium" :class="TONES[network.network === 'MAINNET' ? 'negative' : 'neutral'].pill">{{ network.network === 'MAINNET' ? 'Mainnet' : 'Testnet' }}</span></td>
              <td class="console-figure px-3 py-2 text-right" :title="network.policyHint">{{ network.confirmations }}</td>
              <td class="console-figure whitespace-nowrap px-3 py-2 text-right" :class="network.head === 'no answer' ? 'text-consoleTextFaint' : ''">{{ network.head }}</td>
              <td class="whitespace-nowrap px-3 py-2 text-right text-xs text-consoleTextDim" :title="formatConsoleDateTime(network.checkpoint?.last_successful_scan_at)">{{ network.lastScan }}</td>
            </tr>
            <tr v-if="!family.networks.length"><td colspan="6" class="py-3 pl-[46px] pr-3 text-consoleTextDim">{{ networksAvailable ? 'No network is registered for this family in this view.' : 'Network reference data is unavailable for this role.' }}<template v-if="allowed('blockchains:list')"> Manage networks in <a :href="`${CONSOLE_BASE_URL}/resource/blockchains`" class="text-consoleLink underline underline-offset-4">Blockchains</a>.</template></td></tr>
          </tbody>
          <tbody v-if="!visibleFamilies.length"><tr><td colspan="6" class="px-4 py-6 text-consoleTextDim" role="status">{{ loading ? 'Loading chain families…' : 'No chain families match this view.' }}</td></tr></tbody>
        </table>
      </div>
      <footer class="flex flex-wrap items-center justify-between gap-2 border-t border-consoleLine px-4 py-3 text-xs text-consoleTextDim"><span>Showing {{ visibleFamilies.length }} families and {{ visibleFamilies.reduce((n, family) => n + family.networks.length, 0) }} networks</span><span>Chains are seeded by the backend — this list is read-only.</span></footer>
    </div>
    <p v-if="loadedAt" class="mt-3 text-xs text-consoleTextFaint">Read {{ formatConsoleDateTime(loadedAt) }} · refreshes every 30 s. Head observations older than 60 s read “no answer”.</p>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import { can } from "./can";
import { chainLogoSrc } from "./chainLogo";
import { chainHue } from "./chainHue";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { formatConsoleDateTime } from "./consoleDate";
import { TONES, type ConsoleTone } from "./consoleTone";
import { chainAge, chainHeadFresh, chainPosition, chainRecordId, chainScannerState, type ChainRow } from "./chainStatus";

const core = useCoreStore();
const allowed = (permission: string) => can(core.adminUser, permission);
const families = ref<ChainRow[]>([]);
const networks = ref<ChainRow[]>([]);
const checkpoints = ref<ChainRow[]>([]);
const policies = ref<ChainRow[]>([]);
const networksAvailable = ref(false);
const checkpointsAvailable = ref(false);
const loading = ref(false);
const error = ref("");
const warnings = ref<string[]>([]);
const loadedAt = ref("");
const now = ref(Date.now());
const filter = ref("all");
const descending = ref(false);
const failedLogos = reactive(new Set<string>());
const recordHref = (resource: string, id: unknown) => `${CONSOLE_BASE_URL}/resource/${resource}/show/${encodeURIComponent(String(id))}`;
const logo = (family: ChainRow) => allowed("custom:reference.read") && !failedLogos.has(String(family.id)) ? chainLogoSrc(family.logo_url) : "";
const networkLabel = (value: unknown) => String(value ?? "Unknown").toLowerCase().replace(/^./, c => c.toUpperCase());

const enrichedNetworks = computed(() => networks.value.map(network => {
  const checkpoint = checkpoints.value.find(row => chainRecordId(row.blockchain_id) === String(network.id) && /^live:[a-z0-9-]+:canonical:v1$/.test(String(row.stream)));
  const policy = policies.value.find(row => row.id === network.id)?.confirmation_policy as ChainRow | undefined;
  const scanner = checkpoint ? chainScannerState(checkpoint, now.value) : null;
  const state = !checkpointsAvailable.value ? "Unknown" : !checkpoint ? "Not running" : scanner === "Scanning" ? chainHeadFresh(checkpoint, now.value) ? "Live" : "No answer" : scanner;
  const tone: ConsoleTone = state === "Live" ? "positive" : state === "Halted" || state === "Stalled" ? "negative" : state === "No answer" || state === "Waiting" ? "warning" : "neutral";
  return { ...network, checkpoint, state, tone,
    confirmations: policy?.mode === "count" ? chainPosition(policy.required_confirmation_count) : policy?.target_phase ? String(policy.target_phase) : "—",
    policyHint: policy ? `Confirmation policy: ${policy.mode}` : "Confirmation policy unavailable",
    head: checkpoint && chainHeadFresh(checkpoint, now.value) ? chainPosition(checkpoint.observed_position) : "no answer",
    lastScan: checkpoint ? chainAge(checkpoint.last_successful_scan_at, now.value) : checkpointsAvailable.value ? "no scanner" : "unknown",
  };
}));
const networkCount = computed(() => networks.value.length);
const composedCount = computed(() => enrichedNetworks.value.filter(network => network.checkpoint).length);
const attention = computed(() => enrichedNetworks.value.filter(network => ["Halted", "Stalled", "No answer"].includes(network.state)));
const visibleFamilies = computed(() => families.value.map(family => ({
  ...family,
  networks: enrichedNetworks.value.filter(network => chainRecordId(network.chain_id) === String(family.id) && (filter.value !== "composed" || network.checkpoint)).sort((a, b) => String(a.network).localeCompare(String(b.network))),
})).filter(family => filter.value === "enabled" ? family.is_active === true : filter.value === "composed" ? family.networks.length > 0 : true).sort((a, b) => String(a.name).localeCompare(String(b.name)) * (descending.value ? -1 : 1)));

async function readRows(resourceId: string, field: string): Promise<ChainRow[]> {
  const rows: ChainRow[] = [];
  for (;;) {
    const answer = await callAdminForthApi({ path: "/get_resource_data", method: "POST", body: { source: "list", resourceId, limit: 200, offset: rows.length, sort: [{ field, direction: "asc" }] } });
    if (!answer || answer.error || !Array.isArray(answer.data)) throw new Error(`${resourceId} unavailable`);
    rows.push(...answer.data);
    if (answer.data.length < 200 || (typeof answer.total === "number" && rows.length >= answer.total)) return rows;
  }
}

async function readPolicies(): Promise<ChainRow[]> {
  const rows: ChainRow[] = [];
  let cursor = "";
  do {
    const response = await fetch(`${CONSOLE_BASE_URL}/api/networks?limit=100${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`, { cache: "no-store" });
    if (!response.ok) throw new Error("Policies unavailable");
    const body = await response.json();
    if (!Array.isArray(body.data)) throw new Error("Policies unavailable");
    rows.push(...body.data);
    cursor = body.page?.has_more ? body.page.next_cursor : "";
  } while (cursor);
  return rows;
}

async function refresh() {
  if (loading.value || !allowed("chains:list")) return;
  loading.value = true;
  error.value = "";
  try {
    const results = await Promise.allSettled([
      readRows("chains", "name"),
      allowed("blockchains:list") ? readRows("blockchains", "name") : Promise.resolve([]),
      allowed("chain_sync_checkpoints:list") ? readRows("chain_sync_checkpoints", "stream") : Promise.resolve([]),
      allowed("custom:reference.read") ? readPolicies() : Promise.resolve([]),
    ]);
    if (results[0].status === "rejected") throw results[0].reason;
    families.value = results[0].value;
    networks.value = results[1].status === "fulfilled" ? results[1].value : [];
    checkpoints.value = results[2].status === "fulfilled" ? results[2].value : [];
    policies.value = results[3].status === "fulfilled" ? results[3].value : [];
    networksAvailable.value = allowed("blockchains:list") && results[1].status === "fulfilled";
    checkpointsAvailable.value = allowed("chain_sync_checkpoints:list") && results[2].status === "fulfilled";
    warnings.value = results.slice(1).flatMap((result, index) => result.status === "rejected" ? [["Network catalogue could not be read.", "Scanner status could not be read.", "Confirmation policies could not be read."][index]] : []);
    loadedAt.value = new Date().toISOString();
  } catch {
    error.value = "Chain reference data could not be refreshed.";
  } finally {
    loading.value = false;
  }
}

let refreshTimer: ReturnType<typeof setInterval>;
let clockTimer: ReturnType<typeof setInterval>;
onMounted(() => { void refresh(); refreshTimer = setInterval(refresh, 30_000); clockTimer = setInterval(() => { now.value = Date.now(); }, 1_000); });
onBeforeUnmount(() => { clearInterval(refreshTimer); clearInterval(clockTimer); });
</script>
