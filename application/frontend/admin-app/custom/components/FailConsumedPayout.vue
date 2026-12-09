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
        <svg
          v-if="attested"
          width="14"
          height="14"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          stroke-width="3"
          stroke-linecap="round"
          stroke-linejoin="round"
        >
          <path d="M5 12.5l4.5 4.5L19 7.5" />
        </svg>
      </span>
      <span>The other transaction did not pay it</span>
    </button>
  </CaseDialog>
</template>

<script setup lang="ts">
import { ref, watch } from "vue";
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
