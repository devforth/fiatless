<template>
  <CaseDialog
    v-model:open="open"
    title="Fail payout"
    :facts="facts"
    note="It can never be paid. Nothing is sent."
    confirm="Fail payout"
    done="Payout failed"
    :ready="attested"
    :send="send"
    @done="emit('done')"
  >
    <!-- The whole 44px line is the checkbox, so the target is never the 20px box alone. -->
    <button
      type="button"
      role="checkbox"
      :aria-checked="attested ? 'true' : 'false'"
      class="case-dialog-check"
      @click="attested = !attested"
    >
      <span aria-hidden="true" class="case-dialog-box">
        <Icon v-if="attested" name="check" :size="14" :width="3" />
      </span>
      <span>The other transaction did not pay it</span>
    </button>
  </CaseDialog>
</template>

<script setup lang="ts">
import { ref, watch } from "vue";
import Icon from "./Icon.vue";
import CaseDialog from "./CaseDialog.vue";
import { consumedNonceRefusal, parseConsumedNonceSubmission } from "../shared/consumedNonce";
import { consoleReply } from "../shared/api";

// Cases opens it for a payout whose nonce another transaction took (consumedNonce.ts offersConsumedNonceExit).
const props = defineProps<{ withdrawalId: string; facts: { k: string; v: string }[] }>();
const open = defineModel<boolean>("open", { required: true });
const emit = defineEmits<{ (e: "done"): void }>();

const attested = ref(false);
watch(open, (value) => {
  if (value) attested.value = false;
});

async function send(reason: string): Promise<string | null> {
  const body = { reason, consumer_is_not_this_payout: attested.value };
  const check = parseConsumedNonceSubmission(props.withdrawalId, body);
  if (!check.ok) return check.error;
  try {
    const reply = await consoleReply(
      "POST",
      `/withdrawals/${encodeURIComponent(props.withdrawalId)}/fail-consumed-nonce`,
      body,
    );
    return reply.ok ? null : consumedNonceRefusal(reply.status, reply.body);
  } catch {
    return "The request did not complete. Reload the page to see whether the payout failed; a failed payout cannot be failed twice.";
  }
}
</script>
