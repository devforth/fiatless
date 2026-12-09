<template>
  <!-- Lines only: the parent owns the <ul> and the read, so Home and the network page list these beside their own. -->
  <AttentionLine
    v-for="incident in incidents"
    :key="incident.id"
    tone="bad"
    :what="incidentLine(incident).what"
    :short="incidentLine(incident).amount"
    :detail="context(incident)"
    :href="movementHref(incident)"
  >
    <form v-if="open === incident.id" @submit.prevent="acknowledge(incident)">
      <label class="flex-1"
        ><span class="sr-only">Reason</span
        ><input v-model="reason" class="s-field" type="text" maxlength="200" placeholder="Reason"
      /></label>
      <button type="submit" class="s-btn" :disabled="busy || !reason.trim()">Acknowledge</button>
      <button type="button" class="s-btn" :disabled="busy" @click="open = null">Cancel</button>
    </form>
    <button v-else-if="mayAcknowledge" type="button" class="s-btn" @click="start(incident.id)">Acknowledge</button>
    <span v-if="open === incident.id && error" role="alert" class="basis-full s-bad">{{ error }}</span>
  </AttentionLine>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { useCoreStore } from "@/stores/core";
import AttentionLine from "./AttentionLine.vue";
import { can } from "../shared/can";
import { networkTitle } from "../shared/chainHue";
import { CONSOLE_BASE_URL } from "../shared/consoleUrl";
import { agoText } from "../shared/homeBalances";
import { ACKNOWLEDGE_KEY, acknowledgeIncident, incidentLine, type Incident } from "../lib/treasuryIncidents";

const props = withDefaults(defineProps<{ incidents: Incident[]; showNetwork?: boolean }>(), { showNetwork: true });
const emit = defineEmits<{ (e: "acknowledged"): void }>();

const core = useCoreStore();
// The route enforces the same key; this only decides rendering.
const mayAcknowledge = computed(() => can(core.adminUser, ACKNOWLEDGE_KEY));

const open = ref<string | null>(null);
const reason = ref("");
const busy = ref(false);
const error = ref("");
const now = ref(Date.now());
let timer: ReturnType<typeof setInterval> | undefined;

function context(incident: Incident): string {
  return [
    props.showNetwork ? networkTitle(incident.chain_name, incident.network) : "",
    agoText(incident.detected_at, now.value),
  ]
    .filter(Boolean)
    .join(" · ");
}

const movementHref = (incident: Incident) =>
  can(core.adminUser, "wallet_transactions:show")
    ? `${CONSOLE_BASE_URL}/resource/wallet_transactions/show/${encodeURIComponent(`${incident.wallet_id}:${incident.chain_asset_id}:${incident.chain_transaction_id}`)}`
    : "";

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
    await acknowledgeIncident(incident.id, text);
    open.value = null;
    emit("acknowledged");
  } catch (cause) {
    error.value = cause instanceof Error ? cause.message : "Could not acknowledge the incident.";
  } finally {
    busy.value = false;
  }
}

onMounted(() => {
  timer = setInterval(() => {
    now.value = Date.now();
  }, 30000);
});
onBeforeUnmount(() => clearInterval(timer));
</script>
