<template>
  <span class="inline-flex">
    <Dialog header="Fail this payout?" :buttons="buttons">
      <template #trigger>
        <button type="button" class="s-btn" @click="reset">Fail payout</button>
      </template>

      <div class="space-y-3 text-sm text-consoleText">
        <p>
          Only for a payout that can never be paid. The merchant is told it failed, and its amount and fee are available
          again. Nothing is sent.
        </p>
        <dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1.5">
          <dt class="s-muted">Payout</dt>
          <dd class="m-0 [overflow-wrap:anywhere] tabular-nums">{{ withdrawalId }}</dd>
          <template v-if="amount"
            ><dt class="s-muted">Amount</dt>
            <dd class="m-0 tabular-nums">{{ amount }}</dd></template
          >
        </dl>
        <label class="block">
          <span class="mb-1 block">Reason</span>
          <Input
            v-model="reason"
            type="text"
            fullWidth
            placeholder="Audit only, e.g. the token was delisted"
            :aria-invalid="reasonError !== '' ? 'true' : 'false'"
          />
        </label>
        <p :class="reasonError ? 's-bad' : 's-muted'">{{ reasonError || "Kept in the audit log with your name." }}</p>
        <p v-if="failure" role="alert" class="s-bad">{{ failure }}</p>
      </div>
    </Dialog>
  </span>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import adminforth from "@/adminforth";
import { Dialog, Input } from "@/afcl";
import { checkCountReason } from "../shared/treasuryCount";
import { failPayoutRefusal, parseFailPayoutSubmission } from "../shared/failPayout";
import { SLOW_TIMEOUT_MS, consoleReply } from "../shared/api";

const props = defineProps<{ withdrawalId: string; amount?: string }>();
// failed: the payout is failed; changed: refused, and the payout may have moved.
const emit = defineEmits<{ (e: "failed"): void; (e: "changed"): void }>();

const reason = ref("");
const sending = ref(false);
const failure = ref("");

const check = computed(() => parseFailPayoutSubmission(props.withdrawalId, { reason: reason.value }));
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
    // The backend's check reads every transfer of the payout's asset, which takes long on a busy network.
    const reply = await consoleReply(
      "POST",
      `/withdrawals/${encodeURIComponent(props.withdrawalId)}/fail`,
      { reason: reason.value },
      { timeoutMs: SLOW_TIMEOUT_MS },
    );
    if (reply.ok) {
      sending.value = false;
      dialog.hide();
      void adminforth.menu.refreshMenuBadges();
      emit("failed");
      return;
    }
    failure.value = failPayoutRefusal(reply.status, reply.body);
  } catch {
    failure.value =
      "The request did not complete. Reload the page to see whether the payout failed; a failed payout cannot be failed twice.";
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
    label: sending.value ? "Failing…" : "Fail payout",
    options: { variant: "danger", disabled: !check.value.ok || sending.value, loader: sending.value },
    onclick: (dialog: { hide: () => void }): void => void submit(dialog),
  },
]);
</script>
