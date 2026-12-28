<template>
  <!-- Lines only: the parent owns the <ul> and the read, so Home can list these beside its payouts. -->
  <AttentionLine
    v-for="item in items"
    :key="item.id"
    :what="`${LANES[isMove(item) ? item.move_kind! : item.lane] ?? item.lane} set aside`"
    :detail="
      [`${item.consecutive_failures} × ${failureWords(item.failure_code)}`, context(item)].filter(Boolean).join(' · ')
    "
    :href="itemHref(item) ?? ''"
  >
    <!-- A sweep, a gas top-up or a held payment's send has no page of its own to end it on. -->
    <FailPayout
      v-if="isMove(item) && can(core.adminUser, END_PAYOUT_DOOR)"
      :withdrawal-id="item.item_id"
      :move="LANES[item.move_kind ?? '']"
      :facts="[{ k: LANES[item.move_kind ?? ''], v: item.payment_hold_id ?? item.item_id }]"
      @done="emit('changed')"
      @refused="emit('changed')"
    />
    <button v-if="mayReturn" type="button" class="s-btn" :disabled="busy !== null" @click="retry(item)">
      {{ busy === item.id ? "Returning…" : "Return" }}
    </button>
    <span v-if="failed === item.id && error" role="alert" class="basis-full s-bad">{{ error }}</span>
  </AttentionLine>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import { can } from "../shared/can";
import { CONSOLE_BASE_URL } from "../shared/consoleUrl";
import { consolePost } from "../shared/api";
import AttentionLine from "./AttentionLine.vue";
import FailPayout from "./FailPayout.vue";
import { END_PAYOUT_DOOR } from "../shared/consoleDoors";
import { waited } from "../shared/homeBalances";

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
  /** payout, sweep, gas_top_up or held_payment for the payout lane's items. */
  move_kind?: string | null;
  /** The held payment a held_payment sends: item_id is the send's own. */
  payment_hold_id?: string | null;
};

const LANES: Record<string, string> = {
  payout: "Payout",
  sweep: "Sweep",
  gas_top_up: "Gas top-up",
  held_payment: "Held payment",
  reconciliation: "Payout reconciliation case",
  sweep_planning: "Sweep planning of a customer address",
  sweep_item: "Sweep of a customer address",
  history: "Wallet history download",
};

// The sweep lanes' and the planner's codes in plain words; any other reads as its words.
const FAILURES: Record<string, string> = {
  deposit_key_mismatch: "its key derives another address",
  balance_projection_invalid: "its balance cannot be read",
  source_or_treasury_holds_code: "a contract holds the address",
  token_transfer_return_unsupported: "the token's transfer is not standard",
};
const failureWords = (code: string) => (Object.hasOwn(FAILURES, code) ? FAILURES[code] : code.replace(/_/g, " "));

// The resource each lane's item_id names; a history job and a sweep reconciliation case have no page.
const RESOURCES: Record<string, string> = {
  payout: "withdrawals",
  reconciliation: "outbound_reconciliation_cases",
  sweep_planning: "deposit_wallets",
  sweep_item: "deposit_wallets",
};

defineProps<{ items: SetAside[] }>();
// changed: a sweep or a top-up was ended here, or its door refused because it moved.
const emit = defineEmits<{ (e: "returned"): void; (e: "changed"): void }>();

const core = useCoreStore();
// The routes enforce the same keys; this only decides rendering.
const mayReturn = computed(() => can(core.adminUser, "custom:lane_items.return"));
const isMove = (item: SetAside) => ["sweep", "gas_top_up", "held_payment"].includes(item.move_kind ?? "");

const busy = ref<string | null>(null);
const failed = ref<string | null>(null);
const error = ref("");
const now = ref(Date.now());
let timer: ReturnType<typeof setInterval> | undefined;

function itemHref(item: SetAside): string | undefined {
  const resource = isMove(item) ? undefined : RESOURCES[item.lane];
  return resource && can(core.adminUser, `${resource}:show`)
    ? `${CONSOLE_BASE_URL}/resource/${resource}/show/${encodeURIComponent(item.item_id)}`
    : undefined;
}

function context(item: SetAside): string {
  const network = item.network ? item.network.charAt(0) + item.network.slice(1).toLowerCase() : "";
  const age = waited(item.quarantined_at, now.value);
  return [[item.chain_name, network].filter(Boolean).join(" "), age === "0 min" ? "just now" : age ? `${age} ago` : ""]
    .filter(Boolean)
    .join(" · ");
}

// The parent re-reads on "returned"; the line leaves only when the backend has deleted the case.
async function retry(item: SetAside) {
  if (busy.value !== null) return;
  busy.value = item.id;
  failed.value = null;
  error.value = "";
  try {
    await consolePost(`/set-aside-items/${encodeURIComponent(item.id)}/return`);
    emit("returned");
  } catch (cause) {
    failed.value = item.id;
    error.value = cause instanceof Error ? cause.message : "Could not send the item to be tried again.";
  } finally {
    busy.value = null;
  }
}

onMounted(() => {
  timer = setInterval(() => {
    now.value = Date.now();
  }, 30000);
});
onBeforeUnmount(() => clearInterval(timer));
</script>
