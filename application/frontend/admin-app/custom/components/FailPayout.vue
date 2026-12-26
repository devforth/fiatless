<template>
  <!-- A stuck payout's second end: nothing paid it. -->
  <ReasonDoor
    label="It was not paid"
    title="End this payout as not paid?"
    :path="`/withdrawals/${encodeURIComponent(withdrawalId)}/fail`"
    :body="{ checked_not_paid: checked, not_paid_by: otherwise }"
    :facts="facts"
    :unready="!checked || heldBy.some((hash) => !otherwise.includes(hash))"
    slow
    note="The payout fails, the merchant is told, and its amount and fee are available again. The merchant may then pay it again, so check the chain first."
    confirm="End as not paid"
    done="Done. The payout ends as failed, at once or in a few minutes."
    @done="emit('done')"
    @refused="emit('refused')"
    @toggle="reset"
  >
    <NotPaidBy v-model="otherwise" :held-by="heldBy" />
    <label class="case-dialog-check">
      <input v-model="checked" type="checkbox" class="h-5 w-5 flex-none" />
      <span>I checked on chain: nothing paid it</span>
    </label>
  </ReasonDoor>
</template>

<script setup lang="ts">
import { ref } from "vue";
import NotPaidBy from "./NotPaidBy.vue";
import ReasonDoor from "./ReasonDoor.vue";

// heldBy: the hashes of the transfers Fiatless knows that paid exactly this payout.
withDefaults(defineProps<{ withdrawalId: string; facts: { k: string; v: string }[]; heldBy?: string[] }>(), {
  heldBy: () => [],
});
// refused: the payout or what is known about it may have changed.
const emit = defineEmits<{ (e: "done"): void; (e: "refused"): void }>();
const checked = ref(false);
const otherwise = ref<string[]>([]);
function reset() {
  checked.value = false;
  otherwise.value = [];
}
</script>
