<template>
  <!-- Lines only: the parent owns the <ul> and the read, so Home can list these beside its payouts. -->
  <li v-for="item in items" :key="item.id" class="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2 text-[13px]">
    <span class="h-1.5 w-1.5 shrink-0 rounded-full" :class="TONES.warning.dot" aria-hidden="true"></span>
    <component :is="itemHref(item) ? 'a' : 'span'" :href="itemHref(item)" class="font-medium hover:text-consoleLink hover:underline">{{ LANES[item.lane] ?? item.lane }} set aside</component>
    <span class="text-consoleTextDim">{{ item.consecutive_failures }} × {{ item.failure_code.replace(/_/g, " ") }}</span>
    <span v-if="context(item)" class="text-consoleTextDim">· {{ context(item) }}</span>
    <button v-if="mayReturn" type="button" class="ml-auto text-consoleLink hover:underline disabled:opacity-50" :disabled="busy !== null" @click="retry(item)">{{ busy === item.id ? "Returning…" : "Retry" }}</button>
    <span v-if="failed === item.id && error" role="alert" class="basis-full text-consoleNegative">{{ error }}</span>
  </li>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import { can } from "./can";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { TONES } from "./consoleTone";
import { waited } from "./homeBalances";

// Rows of GET /admin/api/set-aside-items: an item its lane stopped retrying after the same failure five times.
type SetAside = {
  id: string;
  lane: string;
  item_id: string;
  chain_name: string | null;
  network: string | null;
  failure_code: string;
  consecutive_failures: number;
  quarantined_at: string;
};

const LANES: Record<string, string> = {
  payout: "Payout",
  reconciliation: "Payout reconciliation case",
  sweep_reconciliation: "Sweep reconciliation case",
  sweep_planning: "Deposit wallet (sweep planning)",
  sweep_item: "Deposit wallet (sweep)",
  history: "Wallet history download",
};

// The resource each lane's item_id names; a history job and a sweep reconciliation case have no page.
const RESOURCES: Record<string, string> = {
  payout: "withdrawals",
  reconciliation: "outbound_reconciliation_cases",
  sweep_planning: "deposit_wallets",
  sweep_item: "deposit_wallets",
};

defineProps<{ items: SetAside[] }>();
const emit = defineEmits<{ (e: "returned"): void }>();

const core = useCoreStore();
// The route enforces the same key; this only decides rendering.
const mayReturn = computed(() => can(core.adminUser, "custom:lane_items.return"));

const busy = ref<string | null>(null);
const failed = ref<string | null>(null);
const error = ref("");
const now = ref(Date.now());
let timer: ReturnType<typeof setInterval> | undefined;

function itemHref(item: SetAside): string | undefined {
  const resource = RESOURCES[item.lane];
  return resource && can(core.adminUser, `${resource}:show`)
    ? `${CONSOLE_BASE_URL}/resource/${resource}/show/${encodeURIComponent(item.item_id)}`
    : undefined;
}

function context(item: SetAside): string {
  const network = item.network ? item.network.charAt(0) + item.network.slice(1).toLowerCase() : "";
  const age = waited(item.quarantined_at, now.value);
  return [
    [item.chain_name, network].filter(Boolean).join(" "),
    age === "0 min" ? "just now" : age ? `${age} ago` : "",
  ].filter(Boolean).join(" · ");
}

// The parent re-reads on "returned"; the line leaves only when the backend has deleted the case.
async function retry(item: SetAside) {
  if (busy.value !== null) return;
  busy.value = item.id;
  failed.value = null;
  error.value = "";
  try {
    const response = await fetch(`/admin/api/set-aside-items/${encodeURIComponent(item.id)}/return`, {
      method: "POST",
      cache: "no-store",
      signal: AbortSignal.timeout(30000),
    });
    const body: unknown = await response.json().catch(() => null);
    if (!response.ok) {
      const stated = (body as { error?: unknown } | null)?.error;
      throw new Error(typeof stated === "string" && stated !== "" ? stated : `The request failed (${response.status}).`);
    }
    emit("returned");
  } catch (cause) {
    failed.value = item.id;
    error.value = cause instanceof Error ? cause.message : "Could not return the item to its lane.";
  } finally {
    busy.value = null;
  }
}

onMounted(() => { timer = setInterval(() => { now.value = Date.now(); }, 30000); });
onBeforeUnmount(() => clearInterval(timer));
</script>
