<template>
  <CaseDialog v-model:open="open" title="Acknowledge incident" :facts="facts" confirm="Acknowledge" done="Acknowledged" :send="send"
    @done="emit('done')" />
</template>

<script setup lang="ts">
import CaseDialog from "./CaseDialog.vue";
import { acknowledgeIncident } from "./treasuryIncidents";

const props = defineProps<{ incidentId: string; facts: { k: string; v: string }[] }>();
const open = defineModel<boolean>("open", { required: true });
const emit = defineEmits<{ (e: "done"): void }>();

// The incident closes only when the backend says so; a refusal is the backend's own words.
async function send(reason: string): Promise<string | null> {
  try {
    await acknowledgeIncident(props.incidentId, reason);
    return null;
  } catch (cause) {
    // A refusal is an Error; a dropped request or a timeout is not, and may still have landed.
    return cause instanceof Error && cause.name === "Error"
      ? cause.message : "The request did not complete. Reload the page to see whether it was acknowledged.";
  }
}
</script>
