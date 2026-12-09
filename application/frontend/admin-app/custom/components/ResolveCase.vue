<template>
  <CaseDialog
    v-model:open="open"
    title="Resolve case"
    :facts="facts"
    :note="chosen?.hint ?? 'Check the chain first: say what it shows.'"
    confirm="Resolve"
    done="Case resolved"
    :ready="chosen !== undefined"
    :send="send"
    @done="emit('done')"
  >
    <template #choice>
      <Segmented
        label="What the chain shows"
        :options="options"
        :model-value="outcome"
        @update:model-value="(value) => (outcome = value)"
      />
    </template>
  </CaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import CaseDialog from "./CaseDialog.vue";
import Segmented from "./Segmented.vue";
import { CASE_OUTCOMES, doorRefusal, parseCaseSubmission } from "../shared/consoleDoors";
import { consoleReply } from "../shared/api";

// Cases opens it for a payout's reconciliation case that waits for a person; closing it moves no money.
const props = defineProps<{ caseId: string; facts: { k: string; v: string }[] }>();
const open = defineModel<boolean>("open", { required: true });
const emit = defineEmits<{ (e: "done"): void }>();

const options = CASE_OUTCOMES.map((entry) => ({ id: entry.outcome, label: entry.label }));
const outcome = ref("");
const chosen = computed(() => CASE_OUTCOMES.find((entry) => entry.outcome === outcome.value));
watch(open, (value) => {
  if (value) outcome.value = "";
});

async function send(reason: string): Promise<string | null> {
  const body = { outcome: outcome.value, reason };
  const check = parseCaseSubmission(props.caseId, body);
  if (!check.ok) return check.error;
  try {
    const reply = await consoleReply("POST", `/cases/${encodeURIComponent(props.caseId)}/resolve`, body);
    return reply.ok ? null : doorRefusal(reply.status, reply.body);
  } catch {
    return "The request did not complete. Reload the page to see whether the case was resolved.";
  }
}
</script>
