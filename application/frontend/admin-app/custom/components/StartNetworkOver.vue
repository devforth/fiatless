<template>
  <span class="inline-flex">
    <!-- One name in the dialog: the one listNetworks shows, which the person types back. -->
    <Dialog :header="`Start ${preview.network_name || name} over with this seed?`" :buttons="buttons">
      <template #trigger>
        <button type="button" class="s-btn" @click="reset">Start this network over with this seed…</button>
      </template>

      <div class="space-y-3 text-sm text-consoleText">
        <p>
          Everything Fiatless holds about this network is removed{{
            reseeded ? ", and it is bound to this seed's treasury" : "; its treasury stays bound"
          }}. Back up the database first.
        </p>
        <p v-if="!reseeded">
          Only for a test network that was reset: a node that is syncing or on another network is fixed instead, and
          nothing is lost.
        </p>
        <dl class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1.5">
          <dt class="s-muted">Customer addresses</dt>
          <dd class="m-0">{{ preview.customer_addresses }}</dd>
          <dt class="s-muted">Payments</dt>
          <dd class="m-0">{{ preview.payments }}</dd>
          <dt class="s-muted">Payouts</dt>
          <dd class="m-0">{{ preview.payouts }}</dd>
          <dt class="s-muted">Sweeps</dt>
          <dd class="m-0">{{ preview.sweeps }}</dd>
        </dl>
        <table v-if="preview.assets.length" class="w-full text-left">
          <caption class="s-muted pb-1 text-left">
            {{
              reseeded
                ? "Last known amounts; only the old seed can move what is on the chain"
                : "Last known amounts, read on the chain the node no longer has"
            }}
          </caption>
          <thead>
            <tr>
              <th scope="col" class="font-normal s-muted">Asset</th>
              <th scope="col" class="font-normal s-muted">Ledger</th>
              <th scope="col" class="font-normal s-muted">{{ reseeded ? "Old treasury" : "Treasury" }}</th>
              <th scope="col" class="font-normal s-muted">Customer addresses</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="asset in preview.assets" :key="asset.chain_asset_id">
              <th scope="row" class="font-normal">{{ asset.symbol }}</th>
              <td>{{ asset.ledger }}</td>
              <td>{{ asset.at_treasury }}</td>
              <td>{{ asset.at_customer_addresses }}</td>
            </tr>
          </tbody>
        </table>
        <dl v-if="reseeded" class="grid grid-cols-[max-content_1fr] gap-x-4 gap-y-1.5">
          <dt class="s-muted">Old treasury</dt>
          <dd class="m-0 [overflow-wrap:anywhere]">{{ bound }}</dd>
          <dt class="s-muted">New treasury</dt>
          <dd class="m-0 [overflow-wrap:anywhere]">{{ derived }}</dd>
        </dl>
        <p>Your integration must create new customer addresses on this network: the old ones are gone.</p>
        <p v-if="preview.in_flight" role="alert" class="s-bad">
          {{ preview.in_flight }} payout or sweep is not finished. Let it finish under the seed that signed it, or fail
          it, first.
        </p>
        <label class="block">
          <span class="mb-1 block"
            >Type the network's name, <strong>{{ preview.network_name }}</strong>, to confirm</span
          >
          <Input
            v-model="typed"
            type="text"
            autocomplete="off"
            spellcheck="false"
            fullWidth
            :aria-invalid="typedError !== '' ? 'true' : 'false'"
          />
        </label>
        <p v-if="typedError" class="s-bad">{{ typedError }}</p>
        <label class="block">
          <span class="mb-1 block">Reason</span>
          <Input
            v-model="reason"
            type="text"
            fullWidth
            placeholder="Audit only, e.g. the seed was changed by mistake"
            :aria-invalid="reasonError !== '' ? 'true' : 'false'"
          />
        </label>
        <p :class="reasonError ? 's-bad' : 's-muted'">
          {{ reasonError || "Kept in the audit log with your name and what was removed." }}
        </p>
        <p v-if="failure" role="alert" class="s-bad">{{ failure }}</p>
      </div>
    </Dialog>
  </span>
</template>

<script setup lang="ts">
import { computed, ref } from "vue";
import { Dialog, Input } from "@/afcl";
import { checkCountReason } from "../shared/treasuryCount";
import { parseStartOverSubmission, startOverRefusal, type StartOverPreview } from "../shared/treasuryBinding";
import { SLOW_TIMEOUT_MS, consoleReply } from "../shared/api";

const props = defineProps<{
  networkId: string;
  name: string;
  bound: string;
  derived: string;
  preview: StartOverPreview;
}>();
// started: the network is this seed's now; changed: refused, and the network may have moved.
const emit = defineEmits<{ (e: "started"): void; (e: "changed"): void }>();

const typed = ref("");
const reason = ref("");
const sending = ref(false);
const failure = ref("");

const reseeded = computed(() => props.preview.reason === "seed_changed");
// The browser checks the typing as the backend does; the backend decides.
const matches = computed(() => typed.value.trim() === props.preview.network_name);
const check = computed(() =>
  parseStartOverSubmission(props.networkId, { typed_name: typed.value, reason: reason.value }),
);
const typedError = computed(() =>
  typed.value.trim().length >= props.preview.network_name.length && !matches.value ? "Not the network's name" : "",
);
const reasonError = computed(() => {
  if (reason.value.trim() === "") return "";
  const result = checkCountReason(reason.value);
  return result.ok ? "" : result.error;
});

function reset() {
  typed.value = "";
  reason.value = "";
  failure.value = "";
}

async function submit(dialog: { hide: () => void }) {
  if (!check.value.ok || !matches.value || props.preview.in_flight > 0 || sending.value) return;
  sending.value = true;
  failure.value = "";
  try {
    const reply = await consoleReply(
      "POST",
      `/treasury-bindings/${encodeURIComponent(props.networkId)}/start-over`,
      { typed_name: typed.value, reason: reason.value },
      { timeoutMs: SLOW_TIMEOUT_MS },
    );
    if (reply.ok) {
      sending.value = false;
      dialog.hide();
      emit("started");
      return;
    }
    failure.value = startOverRefusal(reply.status, reply.body);
  } catch {
    failure.value = "The request did not complete. Reload the page to see whether the network was started over.";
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
    label: sending.value ? "Starting over…" : "Start over",
    options: {
      variant: "danger",
      disabled: !check.value.ok || !matches.value || props.preview.in_flight > 0 || sending.value,
      loader: sending.value,
    },
    onclick: (dialog: { hide: () => void }): void => void submit(dialog),
  },
]);
</script>
