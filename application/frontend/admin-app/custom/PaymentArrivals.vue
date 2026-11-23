<template>
  <!-- The transaction's record page lists what it left undecided; Cases opens the dialog from its row (bare). -->
  <section v-if="!bare && (arrivals.length || loadError)" class="s-card arrivals-panel" aria-labelledby="payment-arrivals-title">
    <h2 id="payment-arrivals-title" class="arrivals-title">Undecided arrivals</h2>
    <p v-if="loadError" role="alert" class="m-0 s-bad">{{ loadError }}</p>
    <ul v-else role="list" class="arrivals-list">
      <li v-for="row in arrivals" :key="row.chain_asset_id" class="arrivals-row">
        <span>{{ addresses(row.incidents) }} · <span class="arrivals-figure">{{ row.amount }} {{ row.symbol }}</span></span>
        <button type="button" class="s-btn" aria-haspopup="dialog" @click="decide(row.chain_asset_id)">Decide<span class="sr-only">, {{ row.amount }} {{ row.symbol }}</span></button>
      </li>
    </ul>
  </section>
  <CaseDialog v-if="decides" v-model:open="open" title="Decide arrival" :facts="shownFacts" :note="NOTES[decision]"
    :confirm="decision === 'accept' ? 'Accept' : 'Dismiss'" :done="decision === 'accept' ? 'Accepted' : 'Dismissed'"
    :ready="chosen !== null" :send="send" @done="decided">
    <template #choice>
      <Segmented v-model="decision" label="Decision" :options="CHOICES" class="self-start" />
      <p v-if="openError" role="alert" class="m-0 s-bad">{{ openError }}</p>
    </template>
  </CaseDialog>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { useCoreStore } from "@/stores/core";
import CaseDialog from "./CaseDialog.vue";
import Segmented from "./Segmented.vue";
import { can } from "./can";
import {
  arrivalsOf, PAYMENT_ARRIVALS_DOOR, parsePaymentArrivalsDecision, paymentArrivalsRefusal, type PaymentArrivals,
} from "./paymentArrivals";
import { errorMessageOf } from "./withdrawalForm";

const props = defineProps<{
  record?: Record<string, unknown> | null;
  bare?: boolean;
  /** Cases: the asset its row decides, and the row's facts until the review answers. */
  asset?: string;
  facts?: { k: string; v: string }[];
}>();
const open = defineModel<boolean>("open", { default: false });
const emit = defineEmits<{ (e: "done"): void }>();

const CHOICES = [{ id: "accept", label: "Accept" }, { id: "dismiss", label: "Dismiss" }];
const NOTES: Record<string, string> = {
  accept: "Customers are credited. It cannot be undone.",
  dismiss: "Nothing is credited. It cannot be accepted later.",
};

const core = useCoreStore();
const decides = computed(() => can(core.adminUser, PAYMENT_ARRIVALS_DOOR));
const id = computed(() => String(props.record?.id ?? ""));
const url = computed(() => `/admin/api/transactions/${encodeURIComponent(id.value)}/unrequested-arrivals`);

const arrivals = ref<PaymentArrivals[]>([]);
const loadError = ref("");
const openError = ref("");
const assetId = ref(props.asset ?? "");
const decision = ref<"accept" | "dismiss">("accept");
const done = ref(false);
const chosen = computed(() => arrivals.value.find((row) => row.chain_asset_id === assetId.value) ?? null);
const addresses = (count: number) => `${count} ${count === 1 ? "address" : "addresses"}`;

// The review answers what deciding covers now, so its figures replace the row's.
const shownFacts = computed(() => {
  const row = chosen.value;
  if (!row) return props.facts ?? [];
  const network = props.facts?.find((fact) => fact.k === "Network");
  return [
    { k: props.bare ? "Arrival" : "Addresses", v: addresses(row.incidents) },
    ...(network ? [network] : []),
    { k: "Amount", v: `${row.amount} ${row.symbol}` },
    ...(row.shared ? [{ k: "Other payments", v: `${row.shared_amount} ${row.symbol}` }] : []),
  ];
});

// Read only by a role that can decide: the review is the door's own.
async function load(): Promise<string> {
  if (!decides.value || id.value === "") return "";
  try {
    const response = await fetch(url.value, { cache: "no-store", signal: AbortSignal.timeout(30000) });
    const answer: unknown = await response.json().catch(() => null);
    const read = response.ok ? arrivalsOf(answer) : null;
    arrivals.value = read ?? [];
    return read ? "" : `Undecided arrivals could not be read: ${response.ok ? "the backend sent an unexpected answer" : errorMessageOf(answer, response.status)}`;
  } catch {
    arrivals.value = [];
    return "Undecided arrivals could not be read: the request did not complete. Reload the page.";
  }
}

// The record page hands the record in after it loads.
watch(() => props.record?.id, async () => { if (!props.bare) loadError.value = await load(); }, { immediate: true });

async function opened() {
  decision.value = "accept";
  if (!props.bare) return;
  openError.value = "";
  openError.value = await load();
  if (!openError.value && !chosen.value) openError.value = "Nothing is undecided here now.";
}
watch(open, (value) => {
  if (value) void opened();
  else if (done.value && !props.bare) window.location.reload();
});
onMounted(() => { if (open.value) void opened(); });

function decide(asset: string) {
  assetId.value = asset;
  open.value = true;
}

function decided() {
  done.value = true;
  emit("done");
}

async function send(reason: string): Promise<string | null> {
  const row = chosen.value;
  if (!row) return "Nothing is undecided here now.";
  const body = { chain_asset_id: row.chain_asset_id, decision: decision.value, incidents: row.incidents, amount: row.amount, review: row.review, reason };
  const check = parsePaymentArrivalsDecision(id.value, body);
  if (!check.ok) return check.error;
  try {
    const response = await fetch(url.value, {
      method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body), cache: "no-store",
      signal: AbortSignal.timeout(60000),
    });
    if (response.ok) return null;
    return paymentArrivalsRefusal(response.status, await response.json().catch(() => null));
  } catch {
    return "The request did not complete. Reload the page to see whether the arrivals were decided; they are decided once.";
  }
}
</script>

<style scoped>
.arrivals-panel { display: flex; flex-direction: column; gap: 8px; margin-top: 16px; padding: 12px 16px; color: #E9EEF4; font-size: 14px; line-height: 20px; }
.arrivals-title { margin: 0; font-size: 14px; line-height: 20px; font-weight: 600; }
.arrivals-list { list-style: none; margin: 0; padding: 0; }
.arrivals-row { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 8px 16px; min-height: 52px; }
.arrivals-row + .arrivals-row { border-top: 1px solid #212B35; }
.arrivals-figure { font-weight: 600; font-variant-numeric: tabular-nums; }
</style>
