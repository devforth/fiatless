<template>
  <!-- The alarm that the ledger counts more than the chain holds: a credit it counts twice is taken back. -->
  <CaseDialog
    v-model:open="open"
    title="Take back this credit?"
    :facts="[
      ...facts,
      { k: 'Above the chain', v: money(excess) },
      ...(lost ? [{ k: LEFT_BY_READINGS, v: money(lost) }] : []),
      ...(credits.length > 1 ? [] : [{ k: 'Credit', v: named(chosen) }]),
    ]"
    :note="note"
    confirm="Take back"
    done="Taken back. The next comparison shows what is left."
    :ready="!locked"
    :send="send"
    @done="emit('done')"
  >
    <template v-if="credits.length > 1" #choice>
      <label class="block">
        <span class="s-muted mb-1 block">Which credit</span>
        <select v-model="picked" class="s-field">
          <option v-for="credit in credits" :key="credit.id" :value="credit.id">{{ named(credit) }}</option>
        </select>
      </label>
    </template>
  </CaseDialog>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import CaseDialog from "./CaseDialog.vue";
import { consoleReply } from "../shared/api";
import { formatConsoleDateTime } from "../shared/consoleDate";
import { doorRefusal } from "../shared/consoleDoors";
import { LEFT_BY_READINGS, type GapCredit } from "../shared/depositGapCredit";
import { formatAssetAmount } from "../shared/exactDecimal";

// excess: what the alarm counts above the chain. lost: what left the address in no recorded transaction, by its
// readings. credits: every credit at its address, the nearest the excess first.
const props = defineProps<{
  gapId: string;
  excess: string;
  lost: string | null;
  symbol: string;
  credits: GapCredit[];
  facts: { k: string; v: string }[];
}>();
const open = defineModel<boolean>("open", { required: true });
// refused: the alarm or its credits may have changed.
const emit = defineEmits<{ (e: "done"): void; (e: "refused"): void }>();
const picked = ref(props.credits[0].id);
const chosen = computed(() => props.credits.find((credit) => credit.id === picked.value) ?? props.credits[0]);

const money = (amount: string) => `${formatAssetAmount(amount).exact} ${props.symbol}`.trim();
const named = (credit: GapCredit) => `${money(credit.amount)}, ${formatConsoleDateTime(credit.at) || "no date"}`;
// The door refuses a credit above the excess while money left the address by its readings.
const locked = computed(
  () => !!props.lost && chosen.value.gap_after !== "0" && !chosen.value.gap_after.startsWith("-"),
);
// What the next comparison should find.
const after = computed(() => {
  const left = chosen.value.gap_after;
  if (left === "0")
    return props.lost
      ? "The case then closes, and no alarm shows that loss any more."
      : "The case then closes by itself.";
  if (left.startsWith("-")) return `A case of ${money(left.slice(1))} stays: go through it again.`;
  return (
    `A deposit gap of ${money(left)} then opens for payments not recorded yet: credit it. ` +
    "If it is smaller and no payment was recorded since, money may have left the address: do not credit it."
  );
});
const note = computed(
  () =>
    (props.lost ? `By the address's readings ${money(props.lost)} left it in no recorded transaction. ` : "") +
    (locked.value
      ? "A credit larger than the amount above the chain would hide that, so it cannot be taken back: " +
        "look for the outflow on an explorer first."
      : `Only if the ledger recorded a payment this credit already covers${props.lost ? ", or the node answered wrong" : ""}: ` +
        "check the address on an explorer first. The customer's credit goes back whole and the merchant is told. " +
        `${after.value} It cannot be undone here.`),
);

async function send(reason: string): Promise<string | null> {
  try {
    const reply = await consoleReply("POST", `/deposit-gaps/${encodeURIComponent(props.gapId)}/reverse-credit`, {
      credit_id: chosen.value.id,
      expected_excess: props.excess,
      reason,
    });
    if (reply.ok) return null;
    emit("refused");
    return doorRefusal(reply.status, reply.body);
  } catch {
    return "The request did not complete. Reload the page to see whether it went through.";
  }
}
</script>
