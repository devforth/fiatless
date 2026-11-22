<template>
  <main class="p-6 text-consoleText" :aria-busy="loading">
    <template v-if="!loading && !error">
      <LiveUpdates :topics="['sync']" @change="refresh('status')" />
      <LiveUpdates :topics="['sweeps']" @change="refresh('sweeps')" />
    </template>
    <PageHeader title="Networks">
      <template #actions><AddEVMChain :admin-user="user" /><AddToken :admin-user="user" /></template>
    </PageHeader>
    <p v-if="error" role="alert" class="mb-3 text-sm text-consoleNegative">{{ error }}</p>
    <p v-for="(message, part) in warnings" :key="part" class="mb-3 text-sm text-consoleWarning">{{ message }}</p>
    <p v-if="sweepNote" class="mb-3 text-sm text-consoleTextDim">{{ sweepNote }}</p>
    <p v-if="listingNote" class="mb-3 text-sm text-consoleTextDim">{{ listingNote }}</p>
    <div class="overflow-x-auto rounded-md border border-consoleLineStrong bg-consoleSurface">
      <table class="w-full text-left text-sm">
        <thead class="bg-consoleRaised text-xs uppercase tracking-wide text-consoleTextDim">
          <tr>
            <th scope="col" class="px-4 py-2">Network</th>
            <th scope="col" class="px-4 py-2">Status</th>
            <th scope="col" class="px-4 py-2">Sweeping</th>
            <th scope="col" class="px-4 py-2 text-right">Confirmations</th>
            <th scope="col" class="px-4 py-2">Last scan</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="network in shown" :key="network.id" class="border-t border-consoleLine">
            <td class="px-4 py-2.5 font-medium">
              <a v-if="can(user, 'blockchains:show')" :href="`${CONSOLE_BASE_URL}/resource/blockchains/show/${encodeURIComponent(network.id)}`" class="hover:text-consoleLink hover:underline">{{ networkLabel(network) }}</a>
              <template v-else>{{ networkLabel(network) }}</template>
            </td>
            <td class="px-4 py-2.5">
              <span v-if="statusOf(network)" class="whitespace-nowrap rounded-full border px-2.5 py-0.5 text-xs font-semibold" :class="TONES[statusOf(network)!.tone].pill" :title="String(checkpointOf(network)?.halt_reason ?? '')">{{ statusOf(network)!.label }}</span>
              <span v-else class="text-consoleTextFaint">—</span>
            </td>
            <td class="px-4 py-2.5">{{ inMode(network) ? sweepingLabel(sweeps[network.id]) : 'Off' }}</td>
            <td class="px-4 py-2.5 text-right tabular-nums">{{ confirmationsOf(network) }}</td>
            <td class="px-4 py-2.5 text-consoleTextDim" :title="formatConsoleDateTime(checkpointOf(network)?.last_successful_scan_at)">{{ lastScan(network) }}</td>
          </tr>
          <tr v-if="!shown.length"><td colspan="5" class="px-4 py-6 text-center text-consoleTextDim">{{ loading ? 'Loading networks…' : 'No networks.' }}</td></tr>
        </tbody>
      </table>
    </div>
    <button v-if="otherCount" type="button" class="mt-3 text-sm text-consoleLink hover:underline" @click="showOther = !showOther">
      {{ showOther ? `Hide ${otherMode} networks` : `Show ${otherCount} ${otherMode} networks` }}
    </button>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import PageHeader from "./PageHeader.vue";
import AddEVMChain from "./AddEVMChain.vue";
import AddToken from "./AddToken.vue";
import LiveUpdates from "./LiveUpdates.vue";
import { can } from "./can";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { formatConsoleDateTime } from "./consoleDate";
import { TONES } from "./consoleTone";
import { networkLabel } from "./coinDeployments";
import { runtimeCatalog } from "./catalogData";
import { isMainnetNetwork } from "./networkMode";
import { resolveDeploymentMode, runtimeModeMeta } from "./deploymentMode";
import { chainAge, chainTimestamp, networkStatus, sweepingLabel, type ChainRow, type ConfirmationRule, type SweepSnapshot } from "./chainStatus";
import { answerOf, loadSweepAssets, serverSweepPolicyNote } from "./sweeps";
import { serverListingNote } from "./addToken";

type Network = { id: string; name: string; network: string };
type Status = { checkpoints: ChainRow[]; history: ChainRow[] };

const core = useCoreStore();
const user = computed(() => core.adminUser);
const modeMeta = computed(() => runtimeModeMeta(core.config));
const mode = computed(() => resolveDeploymentMode(modeMeta.value));
const otherMode = computed(() => (mode.value === "mainnet" ? "testnet" : "mainnet"));
const sweepNote = computed(() => serverSweepPolicyNote(modeMeta.value));
const listingNote = computed(() => serverListingNote(modeMeta.value));

const networks = ref<Network[]>([]);
const status = ref<Status | null>(null);
const rules = ref<Record<string, ConfirmationRule | null>>({});
const sweeps = ref<Record<string, SweepSnapshot>>({});
const loading = ref(true);
const error = ref("");
const warnings = ref<Record<string, string>>({});
const showOther = ref(false);
const now = ref(Date.now());

const inMode = (network: Network) => (isMainnetNetwork(network.network) ? "mainnet" : "testnet") === mode.value;
const otherCount = computed(() => networks.value.filter((network) => !inMode(network)).length);
const shown = computed(() => networks.value.filter((network) => showOther.value || inMode(network)));
const rowOf = (rows: ChainRow[] | undefined, network: Network) => rows?.find((row) => row.blockchain_id === network.id);
const checkpointOf = (network: Network) => rowOf(status.value?.checkpoints, network);
// Another mode's networks are records here, whatever an old checkpoint says.
const statusOf = (network: Network) => {
  if (!status.value) return null;
  const history = rowOf(status.value.history, network);
  return networkStatus(inMode(network) ? checkpointOf(network) : undefined, history?.status, now.value, history?.failure_code);
};
const lastScan = (network: Network) => {
  const at = checkpointOf(network)?.last_successful_scan_at;
  return chainTimestamp(at) === null ? "—" : chainAge(at, now.value);
};
function confirmationsOf(network: Network) {
  const rule = rules.value[network.id];
  if (rule?.mode === "count" && rule.required_confirmation_count !== null) return String(rule.required_confirmation_count);
  return rule?.target_phase ? rule.target_phase.replaceAll("_", " ") : "—";
}

async function loadNetworks() {
  const rows: Network[] = [];
  for (;;) {
    const answer = await callAdminForthApi({ path: "/get_resource_data", method: "POST", body: {
      source: "list", resourceId: "blockchains", limit: 100, offset: rows.length, filters: [], sort: [{ field: "name", direction: "asc" }],
    } });
    if (!answer || answer.error || !Array.isArray(answer.data)) throw new Error(answer?.error || "Networks could not be read.");
    rows.push(...answer.data);
    if (answer.data.length < 100) return rows;
  }
}

// One sweep read per network running here: the lane state lives in the backend process, not in a table.
async function loadSweeps() {
  const found: Record<string, SweepSnapshot> = {};
  const failed = (await Promise.allSettled(networks.value.filter(inMode).map(async (network) => {
    found[network.id] = await loadSweepAssets(network.id);
  }))).filter((result) => result.status === "rejected").length;
  // A network whose read failed keeps its last good snapshot.
  sweeps.value = { ...sweeps.value, ...found };
  if (failed) throw new Error(`Sweeping is unavailable for ${failed} ${failed === 1 ? "network" : "networks"}.`);
}

// A signal re-reads only the part it moves; a part whose read fails keeps its last good answer.
const parts: Record<string, () => unknown> = {
  status: () => fetch("/admin/api/networks/status", { cache: "no-store" }).then((response) => answerOf<Status>(response)).then((answer) => { status.value = answer; now.value = Date.now(); }),
  rules: () => can(user.value, "custom:reference.read") && runtimeCatalog<{ id: string; confirmation_policy: ConfirmationRule | null }>(user.value, "networks")
    .then((rows) => { rules.value = Object.fromEntries(rows.map((row) => [row.id, row.confirmation_policy])); }),
  sweeps: () => can(user.value, "blockchains:show") && !sweepNote.value && loadSweeps(),
};

async function refresh(part: string) {
  try {
    await parts[part]();
    delete warnings.value[part];
  } catch (cause) {
    warnings.value[part] = cause instanceof Error ? cause.message : "Some network details are unavailable.";
  }
}

onMounted(async () => {
  try {
    networks.value = await loadNetworks();
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "Networks could not be read.";
    loading.value = false;
    return;
  }
  await Promise.all(Object.keys(parts).map((part) => refresh(part)));
  loading.value = false;
});
</script>
