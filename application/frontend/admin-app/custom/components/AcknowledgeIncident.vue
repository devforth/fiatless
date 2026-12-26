<template>
  <CaseDialog
    v-model:open="open"
    title="Acknowledge incident"
    :facts="facts"
    :note="note"
    confirm="Acknowledge"
    done="Acknowledged"
    :send="send"
    @done="emit('done')"
  >
    <template v-if="asks" #choice>
      <div>
        <p aria-hidden="true" class="m-0 mb-1 text-consoleTextDim">Was this a payout?</p>
        <Segmented
          label="Was this a payout?"
          :options="answers"
          :model-value="answer"
          @update:model-value="(value) => (answer = value)"
        />
      </div>
    </template>
  </CaseDialog>
</template>

<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { useCoreStore } from "@/stores/core";
import CaseDialog from "./CaseDialog.vue";
import Segmented from "./Segmented.vue";
import { can } from "../shared/can";
import { RELEASE_PAYOUT_DOOR } from "../shared/consoleDoors";
import { ConsoleError } from "../shared/api";
import { ASKS_WAS_IT_A_PAYOUT, acknowledgeIncident } from "../lib/treasuryIncidents";

const props = defineProps<{ incidentId: string; facts: { k: string; v: string }[]; kind?: string }>();
const open = defineModel<boolean>("open", { required: true });
const emit = defineEmits<{ (e: "done"): void }>();

const core = useCoreStore();
// A transfer made outside Fiatless may have paid a payout by hand: a "no" ends the hold it puts on the payouts it pays
// exactly, so it takes the release door's key. A landed payout's own transfer is never asked.
const asks = computed(() => ASKS_WAS_IT_A_PAYOUT.has(props.kind ?? ""));
const mayAnswerNo = computed(() => can(core.adminUser, RELEASE_PAYOUT_DOOR));
const answers = computed(() => [
  { id: "", label: "Not sure" },
  { id: "yes", label: "Yes" },
  ...(mayAnswerNo.value ? [{ id: "no", label: "No" }] : []),
]);
const answer = ref("");
watch(open, (value) => {
  if (value) answer.value = "";
});

const note = computed(() => {
  if (!asks.value) return "";
  if (answer.value === "no") {
    return "A payout this transfer pays exactly is sent. Answer no only once you checked on chain that it paid something else. After a restore, a payout requested since the backup is not shown here: ask the merchants for this hash first, and answer “Not sure” until then.";
  }
  return `A payout this transfer pays exactly keeps waiting, so it is not paid twice. Check what it paid, then end or send the payout on its page.${
    mayAnswerNo.value ? "" : " Only a role that may send such a payout can answer no."
  }`;
});

// The incident closes only when the backend says so; a refusal is the backend's own words.
async function send(reason: string): Promise<string | null> {
  try {
    await acknowledgeIncident(props.incidentId, reason, asks.value && answer.value === "no");
    return null;
  } catch (cause) {
    // A refusal came back with a status; a dropped request or a timeout (status 0) did not, and may still have landed.
    return cause instanceof ConsoleError && cause.status !== 0
      ? cause.message
      : "The request did not complete. Reload the page to see whether it was acknowledged.";
  }
}
</script>
