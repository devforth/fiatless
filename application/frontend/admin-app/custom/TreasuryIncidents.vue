<template>
  <!-- Lines only: the parent owns the <ul> and the read, so Home can list these beside its payouts. -->
  <li v-for="incident in incidents" :key="incident.id" class="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2 text-[13px]">
    <span class="h-1.5 w-1.5 shrink-0 rounded-full" :class="TONES.negative.dot" aria-hidden="true"></span>
    <component :is="movementHref(incident) ? 'a' : 'span'" :href="movementHref(incident)" :title="incident.tx_hash ?? undefined" class="font-medium hover:text-consoleLink hover:underline">{{ sentence(incident) }}</component>
    <span v-if="context(incident)" class="text-consoleTextDim">· {{ context(incident) }}</span>
    <form v-if="open === incident.id" class="flex min-w-[18rem] flex-1 items-center gap-2" @submit.prevent="acknowledge(incident)">
      <label class="flex-1"><span class="sr-only">Reason</span><Input type="text" fullWidth v-model="reason" maxlength="200" placeholder="Reason, e.g. the old deployment's payout" /></label>
      <Button :disabled="busy || !reason.trim()" :loader="busy">Acknowledge</Button>
      <Button type="button" variant="secondary" :disabled="busy" @click="open = null">Cancel</Button>
    </form>
    <button v-else-if="mayAcknowledge" type="button" class="ml-auto text-consoleLink hover:underline" @click="start(incident.id)">Acknowledge</button>
    <span v-if="open === incident.id && error" role="alert" class="basis-full text-consoleNegative">{{ error }}</span>
  </li>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { Button, Input } from "@/afcl";
import { useCoreStore } from "@/stores/core";
import { can } from "./can";
import { CONSOLE_BASE_URL } from "./consoleUrl";
import { TONES } from "./consoleTone";
import { formatAssetAmount } from "./exactDecimal";
import { waited } from "./homeBalances";

// Rows of GET /admin/api/treasury-incidents.
type Incident = {
  id: string;
  chain_name: string | null;
  network: string | null;
  wallet_id: string;
  chain_asset_id: string;
  chain_transaction_id: string;
  tx_hash: string | null;
  symbol: string | null;
  amount: string;
  kind: string;
  detected_at: string;
};

const props = withDefaults(defineProps<{ incidents: Incident[]; showNetwork?: boolean }>(), { showNetwork: true });
const emit = defineEmits<{ (e: "acknowledged"): void }>();

const core = useCoreStore();
// The route enforces the same key; this only decides rendering.
const mayAcknowledge = computed(() => can(core.adminUser, "custom:treasury_incidents.acknowledge"));

const open = ref<string | null>(null);
const reason = ref("");
const busy = ref(false);
const error = ref("");
const now = ref(Date.now());
let timer: ReturnType<typeof setInterval> | undefined;

// The amount is the treasury's signed movement in the asset.
function sentence(incident: Incident): string {
  const amount = formatAssetAmount(incident.amount);
  const size = (signed: boolean) => `${signed ? amount.text : amount.text.replace(/^-/, "")}${amount.truncated ? "…" : ""}${incident.symbol ? ` ${incident.symbol}` : ""}`;
  if (incident.kind === "reserved_input_spent") return `A payout's reserved coin was spent outside Fiatless (${size(true)})`;
  if (incident.kind !== "outside_outflow") return `Treasury incident: ${incident.kind.replace(/_/g, " ")} (${size(true)})`;
  return amount.text.startsWith("-") ? `Treasury sent ${size(false)} outside Fiatless` : `Treasury moved +${size(false)} outside Fiatless`;
}

function context(incident: Incident): string {
  const network = incident.network ? incident.network.charAt(0) + incident.network.slice(1).toLowerCase() : "";
  const age = waited(incident.detected_at, now.value);
  return [
    props.showNetwork ? [incident.chain_name, network].filter(Boolean).join(" ") : "",
    age === "0 min" ? "just now" : age ? `${age} ago` : "",
  ].filter(Boolean).join(" · ");
}

const movementHref = (incident: Incident) => can(core.adminUser, "wallet_transactions:show")
  ? `${CONSOLE_BASE_URL}/resource/wallet_transactions/show/${encodeURIComponent(`${incident.wallet_id}:${incident.chain_asset_id}:${incident.chain_transaction_id}`)}`
  : undefined;

function start(id: string) {
  open.value = id;
  reason.value = "";
  error.value = "";
}

// The parent re-reads on "acknowledged"; the incident leaves the list only when the backend says it is closed.
async function acknowledge(incident: Incident) {
  const text = reason.value.trim();
  if (busy.value || text === "") return;
  busy.value = true;
  error.value = "";
  try {
    const response = await fetch(`/admin/api/treasury-incidents/${encodeURIComponent(incident.id)}/acknowledge`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ reason: text }),
      cache: "no-store",
      signal: AbortSignal.timeout(30000),
    });
    const body: unknown = await response.json().catch(() => null);
    if (!response.ok) {
      const stated = (body as { error?: unknown } | null)?.error;
      throw new Error(typeof stated === "string" && stated !== "" ? stated : `The request failed (${response.status}).`);
    }
    open.value = null;
    emit("acknowledged");
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "Could not acknowledge the incident.";
  } finally {
    busy.value = false;
  }
}

onMounted(() => { timer = setInterval(() => { now.value = Date.now(); }, 30000); });
onBeforeUnmount(() => clearInterval(timer));
</script>
