<template>
  <!-- A stuck payout's second end, the treasury did not pay it; a sweep's or a gas top-up's only one. -->
  <ReasonDoor
    label="It was not paid"
    :title="`End this ${move ? move.toLowerCase() : 'payout'} as not paid?`"
    :path="`/withdrawals/${encodeURIComponent(withdrawalId)}/fail`"
    :body="{ checked_not_paid: checked, not_paid_by: otherwise }"
    :facts="facts"
    :unready="!checked || [...heldBy, ...mayLand].some((hash) => !otherwise.includes(hash))"
    slow
    :note="move === 'Held payment' ? HELD_NOTE : move ? MOVE_NOTE : PAYOUT_NOTE"
    confirm="End as not paid"
    done="Done. It ends as failed, at once or in a few minutes."
    @done="emit('done')"
    @refused="emit('refused')"
    @toggle="toggle"
  >
    <NotPaidBy v-model="otherwise" :held-by="heldBy" :may-land="mayLand" />
    <label class="case-dialog-check">
      <input v-model="checked" type="checkbox" class="h-5 w-5 flex-none" />
      <span>I checked on chain: {{ move ? "it did not go through" : "the treasury did not pay it" }}</span>
    </label>
  </ReasonDoor>
</template>

<script setup lang="ts">
import { ref } from "vue";
import NotPaidBy from "./NotPaidBy.vue";
import ReasonDoor from "./ReasonDoor.vue";

const PAYOUT_NOTE =
  "The payout fails, the merchant is told, and its amount and fee are available again. The merchant may then pay it " +
  "again, so check the chain first.";
const MOVE_NOTE =
  "What it held is available again. While Auto sweep is on, its address is swept again by itself in about an hour.";
const HELD_NOTE =
  "The payment waits for a new answer, and the merchant is told. A new send pays it again, so check the chain first.";
// heldBy: the hashes of the transfers Fiatless knows that paid exactly this payout. mayLand: an equal failed payout's,
// which may still arrive. move: "Sweep", "Gas top-up" or "Held payment".
withDefaults(
  defineProps<{
    withdrawalId: string;
    facts: { k: string; v: string }[];
    heldBy?: string[];
    mayLand?: string[];
    move?: string;
  }>(),
  { heldBy: () => [], mayLand: () => [], move: "" },
);
// refused: the payout or what is known about it may have changed.
const emit = defineEmits<{ (e: "done"): void; (e: "refused"): void; (e: "toggle", open: boolean): void }>();
const checked = ref(false);
const otherwise = ref<string[]>([]);
function toggle(open: boolean) {
  checked.value = false;
  otherwise.value = [];
  emit("toggle", open);
}
</script>
