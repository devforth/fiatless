<template>
  <main class="space-y-6 p-6 text-consoleText">
    <p v-if="error" role="alert" class="text-sm text-consoleNegative">{{ error }}</p>
    <template v-if="network">
      <LiveUpdates :topics="['sync']" @change="refresh('status')" />
      <LiveUpdates :topics="['sweeps']" @change="refresh('sweep')" />
      <LiveUpdates :topics="['balances']" @change="refresh('treasury'); refresh('incidents')" />
      <div>
        <PageHeader :title="networkLabel(network)">
          <template #actions>
            <SweepNow v-if="sweep?.lane_enabled" :record="network" :admin-user="user" :symbols="symbols" @opened="sweeps?.reload()" />
          </template>
        </PageHeader>
        <p v-if="state || headline.length" class="-mt-2 flex flex-wrap items-center gap-2 text-sm text-consoleTextDim">
          <span v-if="state" class="rounded-full border px-2.5 py-0.5 text-xs font-semibold" :class="TONES[state.tone].pill">{{ state.label }}</span>
          <span v-if="headline.length">{{ headline.join(' · ') }}<template v-if="mayChangeRule"> · <a :href="`${CONSOLE_BASE_URL}/resource/confirmation_policy_heads/show/${encodeURIComponent(id)}`" class="text-consoleLink hover:underline">Change</a></template></span>
        </p>
        <p v-if="checkpoint?.halted_at" role="alert" class="mt-2 text-sm text-consoleNegative">Halted at block {{ chainPosition(checkpoint.next_position) }}. Fix the cause, then run clear-halt.</p>
        <p v-else-if="history?.status === 'failed'" :role="historyFailure.alert ? 'alert' : undefined" class="mt-2 text-sm" :class="historyFailure.alert ? 'text-consoleNegative' : 'text-consoleWarning'" :title="String(history.failure_code ?? '')">{{ historyFailure.text }}</p>
        <p v-for="(message, part) in warnings" :key="part" class="mt-2 text-sm text-consoleWarning">{{ message }}</p>
      </div>

      <section v-if="incidents.length" class="space-y-2" aria-labelledby="incidents-heading">
        <h2 id="incidents-heading" class="text-base font-semibold">Needs attention</h2>
        <ul class="divide-y divide-consoleLine rounded-md border border-consoleLineStrong bg-consoleSurface">
          <TreasuryIncidents :incidents="incidents" :show-network="false" @acknowledged="refresh('incidents')" />
        </ul>
      </section>

      <section v-if="treasury && (treasury.address || treasury.balances.length || fundingLines.length || treasury.funding === null)" class="space-y-1" aria-labelledby="treasury-heading">
        <h2 id="treasury-heading" class="text-base font-semibold"><a v-if="walletHref" :href="walletHref" class="hover:underline">Treasury</a><template v-else>Treasury</template></h2>
        <p v-if="treasury.address" class="font-mono text-sm" :title="treasury.address">
          {{ shortAddress(treasury.address) }}
          <a v-if="explorerHref" :href="explorerHref" target="_blank" rel="noopener noreferrer" aria-label="Open in explorer (new tab)" class="text-consoleLink">↗</a>
        </p>
        <ul class="flex flex-wrap gap-x-6 gap-y-1 text-sm tabular-nums">
          <li v-for="balance in treasury.balances" :key="balance.chain_asset_id" :title="formatAssetAmount(balance.confirmed_amount).exact">
            {{ formatAssetAmount(balance.confirmed_amount).text }} <span class="text-consoleTextDim">{{ balance.symbol }}</span>
          </li>
        </ul>
        <ul v-if="fundingLines.length" class="space-y-0.5 pt-1 text-sm">
          <li v-for="line in fundingLines" :key="line.key" :class="line.warn ? 'text-consoleWarning' : 'text-consoleTextDim'">{{ line.text }}<InfoTip :text="line.tip" /></li>
        </ul>
        <p v-else-if="treasury.funding === null" class="pt-1 text-sm text-consoleTextDim">Could not read whether top-ups are counted.</p>
      </section>

      <AssetsPanel v-if="can(user, 'blockchains:show')" :network-id="id" :admin-user="user" :sweep="sweep" @changed="refresh('sweep')" />
      <SweepPanel v-if="can(user, 'blockchains:show')" ref="sweeps" :network-id="id" :symbols="symbols" />

      <section v-if="cases.length" class="space-y-2" aria-labelledby="cases-heading">
        <h2 id="cases-heading" class="text-base font-semibold">Open cases</h2>
        <ul class="space-y-1 text-sm">
          <li v-for="found in cases" :key="found.href">
            <a :href="found.href" class="text-consoleLink hover:underline">{{ found.kind }}</a>
            <span class="text-consoleTextDim"> · {{ found.status }} · {{ formatConsoleDateTime(found.at) }}</span>
          </li>
        </ul>
      </section>

      <RecentTransactions v-if="can(user, 'wallet_transactions:list')" :record="{ id }" :meta="{ field: 'blockchain_id' }" />

      <div class="space-y-2">
        <Evidence v-if="checkpoint" title="Sync" :open="Boolean(checkpoint.halted_at)">
          <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-1">
            <template v-for="[label, value] in syncRows" :key="label"><dt class="text-consoleTextDim">{{ label }}</dt><dd class="break-words tabular-nums">{{ value }}</dd></template>
          </dl>
          <ul v-if="lanes.length" class="mt-3 space-y-1">
            <li v-for="lane in lanes" :key="String(lane.task_name)" class="text-consoleWarning">{{ lane.task_name }} · {{ lane.status }}<span v-if="lane.last_error" class="text-consoleTextDim"> · {{ lane.last_error }}</span></li>
          </ul>
          <a v-if="can(user, 'chain_sync_checkpoints:show')" :href="`${CONSOLE_BASE_URL}/resource/chain_sync_checkpoints/show/${encodeURIComponent(String(checkpoint.id))}`" class="mt-3 inline-block text-consoleLink hover:underline">Open checkpoint</a>
        </Evidence>
        <Evidence title="Identifiers">
          <dl class="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-1">
            <dt class="text-consoleTextDim">Network ID</dt><dd class="break-all font-mono">{{ network.id }}</dd>
            <dt class="text-consoleTextDim">Registered</dt><dd>{{ formatConsoleDateTime(network.created_at) }}</dd>
            <dt class="text-consoleTextDim">Explorer</dt>
            <dd class="break-all font-mono" :title="network.explorer_url"><a v-if="explorerHome" :href="explorerHome.href" target="_blank" rel="noopener noreferrer" class="text-consoleLink hover:underline">{{ explorerHome.hostname }}</a><template v-else>{{ network.explorer_url || '—' }}</template></dd>
            <dt class="text-consoleTextDim">Chain family</dt>
            <dd><a v-if="familyId && can(user, 'chains:show')" :href="`${CONSOLE_BASE_URL}/resource/chains/show/${encodeURIComponent(familyId)}`" class="text-consoleLink hover:underline">{{ familyLabel }}</a><template v-else>{{ familyLabel }}</template></dd>
          </dl>
        </Evidence>
      </div>
    </template>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import PageHeader from "./PageHeader.vue";
import { setPageTitle } from "./pageTitle";
import Evidence from "./Evidence.vue";
import RecentTransactions from "./RecentTransactions.vue";
import AssetsPanel from "./AssetsPanel.vue";
import SweepPanel from "./SweepPanel.vue";
import SweepNow from "./SweepNow.vue";
import LiveUpdates from "./LiveUpdates.vue";
import TreasuryIncidents from "./TreasuryIncidents.vue";
import InfoTip from "./InfoTip.vue";
import { can } from "./can";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { formatConsoleDateTime } from "./consoleDate";
import { formatAssetAmount } from "./exactDecimal";
import { shortAddress, foreignKeyOf } from "./addressDisplay";
import { networkLabel } from "./coinDeployments";
import { blockchainExplorer } from "./blockchainExplorer";
import { runtimeCatalog } from "./catalogData";
import { TONES } from "./consoleTone";
import { chainPosition, explorerAddressUrl, fundingNotes, networkHeadline, networkStatus, treasuryHistoryFailure, type ChainRow, type ConfirmationRule, type TreasuryFunding } from "./chainStatus";
import { answerOf, loadSweepAssets, type SweepAsset } from "./sweeps";

type Row = Record<string, any>;
type Treasury = { wallet_id: string | null; address: string | null; explorer_url: string | null; chain_code: string | null; balances: { chain_asset_id: string; symbol: string; confirmed_amount: string }[]; funding: TreasuryFunding[] | null };
type Status = { checkpoints: ChainRow[]; history: ChainRow[]; lanes: ChainRow[] | null };

const route = useRoute();
const core = useCoreStore();
const user = computed(() => core.adminUser);
const id = computed(() => String(route.params.id ?? ""));

const network = ref<Row | null>(null);
onMounted(() => setPageTitle("Network"));
watch(network, (loaded) => setPageTitle(loaded ? networkLabel(loaded) : "Network"));
const status = ref<Status | null>(null);
const rule = ref<ConfirmationRule | null>(null);
const sweep = ref<{ lane_enabled: boolean; assets: SweepAsset[] } | null>(null);
const treasury = ref<Treasury | null>(null);
const incidents = ref<any[]>([]);
const cases = ref<{ kind: string; status: string; at: unknown; href: string }[]>([]);
const error = ref("");
const warnings = ref<Record<string, string>>({});
const sweeps = ref<InstanceType<typeof SweepPanel> | null>(null);
const now = ref(Date.now());

const ofNetwork = (rows: ChainRow[] | null | undefined) => (rows ?? []).filter((row) => row.blockchain_id === id.value);
const checkpoint = computed(() => ofNetwork(status.value?.checkpoints)[0]);
const history = computed(() => ofNetwork(status.value?.history)[0]);
const lanes = computed(() => ofNetwork(status.value?.lanes));
const state = computed(() => status.value ? networkStatus(checkpoint.value, history.value?.status, now.value) : null);
const headline = computed(() => networkHeadline(checkpoint.value, history.value?.status, rule.value, now.value));
const historyFailure = computed(() => treasuryHistoryFailure(history.value?.failure_code));
const mayChangeRule = computed(() => rule.value?.mode === "count" && can(user.value, "confirmation_policy_heads:show") && can(user.value, "custom:confirmation_policy.configure"));
const symbols = computed(() => Object.fromEntries((sweep.value?.assets ?? []).map((asset) => [asset.id, asset.symbol])));
// The sweep list first: it carries each asset's state.
const fundingLines = computed(() => fundingNotes(treasury.value?.funding ?? [], [
  ...(sweep.value?.assets ?? []),
  ...(treasury.value?.balances ?? []).map((balance) => ({ id: balance.chain_asset_id, symbol: balance.symbol })),
], treasury.value?.chain_code, history.value?.failure_code));
const walletHref = computed(() => treasury.value?.wallet_id && can(user.value, "wallets:show") ? `${CONSOLE_BASE_URL}/resource/wallets/show/${encodeURIComponent(treasury.value.wallet_id)}` : "");
const explorerHref = computed(() => explorerAddressUrl(treasury.value?.explorer_url, treasury.value?.address, treasury.value?.chain_code));
const explorerHome = computed(() => blockchainExplorer(network.value?.explorer_url));
const familyId = computed(() => foreignKeyOf(network.value, "chain_id"));
// AdminForth prefixes hydrated foreign labels with a link glyph.
const familyLabel = computed(() => String(network.value?.chain_id?.label ?? network.value?.chain_id ?? "").replace(/^🔗\s*/, ""));
const syncRows = computed(() => {
  const point = checkpoint.value ?? {};
  return [
    ["Blocks behind", chainPosition(point.scanner_lag)],
    ["Chain head", chainPosition(point.observed_position)],
    ["Next block", chainPosition(point.next_position)],
    ["Safe block", chainPosition(point.safe_position)],
    ["Finalized", chainPosition(point.finalized_position)],
    ["Last scan", formatConsoleDateTime(point.last_successful_scan_at) || "—"],
    ...(point.halt_reason ? [["Halt reason", String(point.halt_reason)]] : []),
  ];
});

async function loadSweep() {
  sweep.value = await loadSweepAssets(id.value);
}

async function openCases(resourceId: string, kind: string, filter: Row) {
  if (!can(user.value, `${resourceId}:list`)) return [];
  const answer = await callAdminForthApi({ path: "/get_resource_data", method: "POST", body: {
    source: "list", resourceId, limit: 20, offset: 0, sort: [],
    filters: [{ field: "blockchain_id", operator: "eq", value: id.value }, filter],
  } });
  if (!answer || answer.error || !Array.isArray(answer.data)) throw new Error(answer?.error || `Could not read ${kind.toLowerCase()} cases.`);
  return answer.data.map((row: Row) => ({
    kind, status: String(row.status).replaceAll("_", " "), at: row.created_at ?? row.detected_at,
    href: `${CONSOLE_BASE_URL}/resource/${resourceId}/show/${encodeURIComponent(row.id)}`,
  }));
}

// A signal re-reads only the part it moves; a part whose read fails keeps its last good answer.
const parts: Record<string, () => unknown> = {
  status: () => can(user.value, "blockchains:list") && fetch("/admin/api/networks/status", { cache: "no-store" }).then((response) => answerOf<Status>(response)).then((answer) => { status.value = answer; now.value = Date.now(); }),
  rule: () => can(user.value, "custom:reference.read") && runtimeCatalog<{ id: string; confirmation_policy: ConfirmationRule | null }>(user.value, "networks")
    .then((rows) => { rule.value = rows.find((row) => row.id === id.value)?.confirmation_policy ?? null; }),
  sweep: () => can(user.value, "blockchains:show") && loadSweep(),
  treasury: () => can(user.value, "wallets:show") && fetch(`/admin/api/networks/${encodeURIComponent(id.value)}/treasury`, { cache: "no-store" }).then((response) => answerOf<Treasury>(response)).then((answer) => { treasury.value = answer; }),
  incidents: () => can(user.value, "custom:balances.read") && fetch(`/admin/api/treasury-incidents?network_id=${encodeURIComponent(id.value)}`, { cache: "no-store" }).then((response) => answerOf<{ incidents: Row[] }>(response)).then((answer) => { incidents.value = Array.isArray(answer.incidents) ? answer.incidents : []; }),
  cases: () => Promise.all([
    openCases("outbound_reconciliation_cases", "Reconciliation", { field: "status", operator: "in", value: ["pending", "retry", "running", "operator_attention"] }),
    openCases("outbound_canonical_reorg_cases", "Reorg", { field: "status", operator: "ne", value: "resolved" }),
  ]).then((found) => { cases.value = found.flat(); }),
};

async function refresh(part: string) {
  try {
    await parts[part]();
    delete warnings.value[part];
  } catch (cause) {
    warnings.value[part] = cause instanceof Error ? cause.message : "Some details could not be read.";
  }
}

async function load() {
  try {
    const answer = await callAdminForthApi({ path: "/get_resource_data", method: "POST", body: {
      resourceId: "blockchains", source: "show", limit: 1, offset: 0, sort: [],
      filters: [{ field: "id", operator: "eq", value: id.value }],
    } });
    if (!answer || answer.error || !Array.isArray(answer.data) || !answer.data[0]) throw new Error(answer?.error || "This network could not be found.");
    network.value = answer.data[0];
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "This network could not be read.";
    return;
  }
  await Promise.all(Object.keys(parts).map((part) => refresh(part)));
}

onMounted(load);
</script>
