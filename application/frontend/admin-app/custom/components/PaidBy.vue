<template>
  <!-- A stuck payout's first end: this transaction paid it. -->
  <ReasonDoor
    label="This transaction paid it"
    title="Which transaction paid this payout?"
    :path="`/withdrawals/${encodeURIComponent(withdrawalId)}/paid-by`"
    :body="{ transaction }"
    :facts="facts"
    :unready="transaction.trim() === ''"
    note="Fiatless checks it on chain: it must send exactly this amount from the treasury to this payout's address. The payout is then confirmed, and nothing is sent. If another payout has the same amount and address, ask the merchant which hash it has for each."
    confirm="It paid this payout"
    done="Done. The payout is confirmed, at once or in a few minutes."
    @done="emit('done')"
    @refused="emit('refused')"
    @toggle="(open) => open && (transaction = heldBy[0] ?? '')"
  >
    <template #choice>
      <label class="block">
        <span class="s-muted mb-1 block">Transaction hash</span>
        <!-- First to focus while it is empty: a hash pasted at once lands here, not in the reason. -->
        <input
          v-model="transaction"
          class="s-field"
          type="text"
          autocomplete="off"
          spellcheck="false"
          :autofocus="heldBy.length === 0"
        />
      </label>
    </template>
  </ReasonDoor>
</template>

<script setup lang="ts">
import { ref } from "vue";
import ReasonDoor from "./ReasonDoor.vue";

// heldBy: the hashes of the transfers Fiatless knows that paid exactly this payout; the first fills the field.
defineProps<{ withdrawalId: string; facts: { k: string; v: string }[]; heldBy: string[] }>();
// refused: the payout or what is known about it may have changed.
const emit = defineEmits<{ (e: "done"): void; (e: "refused"): void }>();
const transaction = ref("");
</script>
