<template>
  <span class="inline-flex">
    <Dialog :header="approve ? 'Approve this payout?' : 'Reject this payout?'" :buttons="buttons">
      <template #trigger>
        <button type="button" :class="approve ? 's-btn s-btn-primary' : 's-btn'" @click="reset">
          {{ approve ? "Approve" : "Reject" }}
        </button>
      </template>

      <div class="space-y-3 text-sm text-consoleText">
        <p v-if="approve && mayLand?.length">
          An earlier payout of this amount to this address failed, but may still arrive. Approved, this one is queued
          but not sent until the earlier one can no longer arrive.
        </p>
        <p v-if="approve && heldBy?.length">
          A transfer already paid this amount to this address. Approved, the payout is queued but not sent until you say
          whether that transfer paid it.
        </p>
        <p v-if="approve && !mayLand?.length && !heldBy?.length">
          It is queued at once and sent like any other payout. It cannot be taken back once sent.
        </p>
        <p v-if="!approve">It fails, and the merchant is told an operator rejected it.</p>
        <dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1.5">
          <dt class="s-muted">Payout</dt>
          <dd class="m-0 [overflow-wrap:anywhere] tabular-nums">{{ withdrawalId }}</dd>
          <template v-if="amount"
            ><dt class="s-muted">Amount</dt>
            <dd class="m-0 tabular-nums">{{ amount }}</dd></template
          >
          <template v-if="destination"
            ><dt class="s-muted">To</dt>
            <dd class="m-0 [overflow-wrap:anywhere]">{{ destination }}</dd></template
          >
          <template v-if="held"
            ><dt class="s-muted">Held</dt>
            <dd class="m-0">{{ held }}</dd></template
          >
        </dl>
        <label class="block">
          <span class="mb-1 block">Reason</span>
          <Input
            v-model="reason"
            type="text"
            fullWidth
            placeholder="Audit only, e.g. finance checked the customer"
            :aria-invalid="reasonError !== '' ? 'true' : 'false'"
          />
        </label>
        <p :class="reasonError ? 's-bad' : 's-muted'">{{ reasonError || "Kept in the audit log with your name." }}</p>
        <NotPaidBy v-if="!approve" v-model="otherwise" :held-by="heldBy ?? []" :may-land="mayLand ?? []" />
        <p v-if="failure" role="alert" class="s-bad">{{ failure }}</p>
      </div>
    </Dialog>
  </span>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import adminforth from "@/adminforth";
import { Dialog, Input } from "@/afcl";
import NotPaidBy from "./NotPaidBy.vue";
import { checkCountReason } from "../shared/treasuryCount";
import { parsePayoutDecision, payoutDecisionRefusal } from "../shared/payoutApproval";
import { consoleReply } from "../shared/api";

const props = defineProps<{
  withdrawalId: string;
  approve: boolean;
  amount?: string;
  held?: string;
  destination?: string;
  /** The hashes of the transfers Fiatless knows that paid exactly this payout: they hold it, and a rejection says what
   * else they paid. */
  heldBy?: string[];
  /** The hashes of an equal failed payout, which may still arrive. */
  mayLand?: string[];
}>();
// decided: approved or rejected; changed: refused, and the payout may have moved.
const emit = defineEmits<{ (e: "decided"): void; (e: "changed"): void }>();

const reason = ref("");
const otherwise = ref<string[]>([]);
const sending = ref(false);
const failure = ref("");

const body = computed(() =>
  props.approve ? { reason: reason.value } : { reason: reason.value, not_paid_by: otherwise.value },
);
const check = computed(() => parsePayoutDecision(props.withdrawalId, props.approve, body.value));
const ready = computed(
  () =>
    check.value.ok &&
    (props.approve ||
      [...(props.heldBy ?? []), ...(props.mayLand ?? [])].every((hash) => otherwise.value.includes(hash))),
);
// What the code's dialog says an approval does; a rejection asks no code.
const approving = computed(() =>
  props.approve
    ? `Send ${props.amount || "this payout"}${props.destination ? ` to ${props.destination}` : ""}`
    : undefined,
);
const reasonError = computed(() => {
  if (reason.value.trim() === "") return "";
  const result = checkCountReason(reason.value);
  return result.ok ? "" : result.error;
});

function reset() {
  reason.value = "";
  otherwise.value = [];
  failure.value = "";
}

async function submit(dialog: { hide: () => void }) {
  if (!ready.value || sending.value) return;
  sending.value = true;
  failure.value = "";
  try {
    const reply = await consoleReply(
      "POST",
      `/withdrawals/${encodeURIComponent(props.withdrawalId)}/${props.approve ? "approve" : "reject"}`,
      body.value,
      { what: approving.value },
    );
    if (reply.ok) {
      sending.value = false;
      dialog.hide();
      void adminforth.menu.refreshMenuBadges();
      emit("decided");
      return;
    }
    failure.value = payoutDecisionRefusal(reply.status, reply.body);
  } catch {
    failure.value = "The request did not complete. Reload the page to see whether the payout was decided.";
  }
  sending.value = false;
  emit("changed");
}

const buttons = computed(() => [
  {
    label: "Cancel",
    options: { variant: "secondary", disabled: sending.value },
    onclick: (dialog: { hide: () => void }): void => dialog.hide(),
  },
  {
    label: sending.value ? (props.approve ? "Approving…" : "Rejecting…") : props.approve ? "Approve" : "Reject",
    options: {
      ...(props.approve ? {} : { variant: "danger" }),
      disabled: !ready.value || sending.value,
      loader: sending.value,
    },
    onclick: (dialog: { hide: () => void }): void => void submit(dialog),
  },
]);
</script>
