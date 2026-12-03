<template>
  <span class="inline-flex">
    <Dialog :header="approve ? 'Approve this payout?' : 'Reject this payout?'" :buttons="buttons">
      <template #trigger>
        <button type="button" :class="approve ? 's-btn s-btn-primary' : 's-btn'" @click="reset">{{ approve ? "Approve" : "Reject" }}</button>
      </template>

      <div class="space-y-3 text-sm text-consoleText">
        <p v-if="approve">It goes to its lane at once and is sent like any other payout. It cannot be taken back once sent.</p>
        <p v-else>It fails with rejected_by_operator and the merchant is told. Nothing was sent.</p>
        <dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1.5">
          <dt class="s-muted">Payout</dt><dd class="m-0 [overflow-wrap:anywhere] tabular-nums">{{ withdrawalId }}</dd>
          <template v-if="amount"><dt class="s-muted">Amount</dt><dd class="m-0 tabular-nums">{{ amount }}</dd></template>
          <template v-if="held"><dt class="s-muted">Held</dt><dd class="m-0">{{ held }}</dd></template>
        </dl>
        <label class="block">
          <span class="mb-1 block">Reason</span>
          <Input v-model="reason" type="text" fullWidth placeholder="Audit only, e.g. finance checked the customer" :aria-invalid="reasonError !== '' ? 'true' : 'false'" />
        </label>
        <p :class="reasonError ? 's-bad' : 's-muted'">{{ reasonError || 'Kept in the audit log with your name.' }}</p>
        <p v-if="failure" role="alert" class="s-bad">{{ failure }}</p>
      </div>
    </Dialog>
  </span>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import adminforth from "@/adminforth";
import { Dialog, Input } from "@/afcl";
import { checkCountReason } from "./treasuryCount";
import { parsePayoutDecision, payoutDecisionRefusal } from "./payoutApproval";

const props = defineProps<{ withdrawalId: string; approve: boolean; amount?: string; held?: string }>();
// decided: approved or rejected; changed: refused, and the payout may have moved.
const emit = defineEmits<{ (e: "decided"): void; (e: "changed"): void }>();

const reason = ref("");
const sending = ref(false);
const failure = ref("");

const check = computed(() => parsePayoutDecision(props.withdrawalId, props.approve, { reason: reason.value }));
const reasonError = computed(() => {
  if (reason.value.trim() === "") return "";
  const result = checkCountReason(reason.value);
  return result.ok ? "" : result.error;
});

function reset() {
  reason.value = "";
  failure.value = "";
}

async function submit(dialog: { hide: () => void }) {
  if (!check.value.ok || sending.value) return;
  sending.value = true;
  failure.value = "";
  try {
    const response = await fetch(`/admin/api/withdrawals/${encodeURIComponent(props.withdrawalId)}/${props.approve ? "approve" : "reject"}`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ reason: reason.value }),
      cache: "no-store",
      signal: AbortSignal.timeout(30000),
    });
    const answer: unknown = await response.json().catch(() => null);
    if (response.ok) {
      sending.value = false;
      dialog.hide();
      void adminforth.menu.refreshMenuBadges();
      emit("decided");
      return;
    }
    failure.value = payoutDecisionRefusal(response.status, answer);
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
    onclick: (dialog: { hide: () => void }) => dialog.hide(),
  },
  {
    label: sending.value ? (props.approve ? "Approving…" : "Rejecting…") : (props.approve ? "Approve" : "Reject"),
    options: { ...(props.approve ? {} : { variant: "danger" }), disabled: !check.value.ok || sending.value, loader: sending.value },
    onclick: (dialog: { hide: () => void }) => void submit(dialog),
  },
]);
</script>
