<template>
  <!-- The alarm that the ledger counts more than the chain holds: a credit it counts twice is taken back. -->
  <ReasonDoor
    label="Take back credit"
    title="Take back this credit?"
    :path="`/deposit-gaps/${encodeURIComponent(gapId)}/reverse-credit`"
    :body="{ credit_id: chosen.id, expected_excess: excess }"
    :facts="[
      ...facts,
      { k: 'Above the chain', v: money(excess) },
      ...(credits.length > 1 ? [] : [{ k: 'Credit', v: named(chosen) }]),
    ]"
    :note="note"
    confirm="Take back"
    done="Taken back. The next comparison shows what is left."
    @done="emit('done')"
    @refused="emit('refused')"
    @toggle="(open) => open && (picked = credits[0].id)"
  >
    <template v-if="credits.length > 1" #choice>
      <label class="block">
        <span class="s-muted mb-1 block">Which credit</span>
        <select v-model="picked" class="s-field">
          <option v-for="credit in credits" :key="credit.id" :value="credit.id">{{ named(credit) }}</option>
        </select>
      </label>
    </template>
  </ReasonDoor>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import ReasonDoor from "./ReasonDoor.vue";
import { formatConsoleDateTime } from "../shared/consoleDate";
import type { GapCredit } from "../shared/depositGapCredit";
import { formatAssetAmount } from "../shared/exactDecimal";

// excess: what the alarm counts above the chain. credits: every credit at its address, the nearest the excess first.
const props = defineProps<{
  gapId: string;
  excess: string;
  symbol: string;
  credits: GapCredit[];
  facts: { k: string; v: string }[];
}>();
// refused: the alarm or its credits may have changed.
const emit = defineEmits<{ (e: "done"): void; (e: "refused"): void }>();
const picked = ref(props.credits[0].id);
const chosen = computed(() => props.credits.find((credit) => credit.id === picked.value) ?? props.credits[0]);

const money = (amount: string) => `${formatAssetAmount(amount).exact} ${props.symbol}`.trim();
const named = (credit: GapCredit) => `${money(credit.amount)}, ${formatConsoleDateTime(credit.at) || "no date"}`;
// What the next comparison should find: a smaller gap than this one means that money left the address meanwhile.
const after = computed(() => {
  const left = chosen.value.gap_after;
  if (left === "0") return "The case then closes by itself.";
  if (left.startsWith("-")) return `A case of ${money(left.slice(1))} stays: go through it again.`;
  return (
    `A deposit gap of ${money(left)} then opens for payments not recorded yet: credit it. ` +
    "If it is smaller, money left the address: do not credit it."
  );
});
const note = computed(
  () =>
    "Only if the ledger recorded a payment this credit already covers: check the address on an explorer first. The " +
    `customer's credit goes back whole and the merchant is told. ${after.value} It cannot be undone here.`,
);
</script>
