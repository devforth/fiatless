<template>
  <!-- The Payment dialog: a modal side panel (native dialog: focus, Esc and the inert page come with it); a click
       beside it closes it too, where the browser knows closedby. -->
  <dialog ref="dialog" class="ledger-drawer" aria-labelledby="payment-title" closedby="any" @close="emit('close')">
    <template v-if="record">
      <div class="ledger-drawer-head">
        <h2 id="payment-title" class="ledger-drawer-title">Payment</h2>
        <div v-if="actions.length" class="relative" @focusout="leave">
          <button
            type="button"
            class="s-icon-btn"
            aria-label="More actions"
            :aria-expanded="menu ? 'true' : 'false'"
            aria-controls="payment-actions"
            @click="menu = !menu"
          >
            <svg width="20" height="20" viewBox="0 0 24 24" fill="currentColor" stroke="none" aria-hidden="true">
              <circle cx="5" cy="12" r="1.7" />
              <circle cx="12" cy="12" r="1.7" />
              <circle cx="19" cy="12" r="1.7" />
            </svg>
          </button>
          <ul v-if="menu" id="payment-actions" class="ledger-menu">
            <li v-for="action in actions" :key="action.label">
              <a v-if="action.external" :href="action.href" target="_blank" rel="noopener noreferrer" class="s-item">{{
                action.label
              }}</a>
              <RouterLink v-else :to="action.href" class="s-item">{{ action.label }}</RouterLink>
            </li>
          </ul>
        </div>
        <button type="button" class="s-icon-btn" aria-label="Close payment" @click="dialog?.close()">
          <svg
            width="20"
            height="20"
            viewBox="0 0 24 24"
            fill="none"
            stroke="currentColor"
            stroke-width="2"
            stroke-linecap="round"
            stroke-linejoin="round"
            aria-hidden="true"
          >
            <path d="M6 6l12 12M18 6 6 18" />
          </svg>
        </button>
      </div>

      <div class="ledger-drawer-top">
        <div class="ledger-amount-row">
          <p class="s-figure ledger-amount" :title="amount.exact">
            <span class="sr-only">Amount: </span>+{{ amount.text }}{{ amount.truncated ? "…" : "" }} {{ record.symbol }}
          </p>
          <ProgressDots v-if="facts.mark.steps.length" label="Progress" :steps="facts.mark.steps" />
        </div>
        <p class="ledger-status" :class="`s-${facts.mark.tone}`">
          <StatusMark :tone="facts.mark.tone" :icon="facts.mark.icon" quiet="" />
          <span class="font-semibold"><span class="sr-only">Status: </span>{{ facts.mark.word }}</span>
          <span v-if="facts.mark.progress" class="s-muted s-num ledger-progress">{{ facts.mark.progress }}</span>
        </p>
      </div>

      <dl class="ledger-facts ledger-drawer-in">
        <div v-if="customerRow">
          <dt>Customer</dt>
          <dd>
            <RouterLink v-if="customerHref" :to="customerHref" class="s-link">
              {{ record.customer }}
              <svg
                width="16"
                height="16"
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                stroke-width="2"
                stroke-linecap="round"
                stroke-linejoin="round"
                aria-hidden="true"
              >
                <path d="M9.5 6l6 6-6 6" />
              </svg>
            </RouterLink>
            <span v-else class="font-semibold">{{ record.customer }}</span>
          </dd>
        </div>
        <div>
          <dt>Network</dt>
          <dd class="font-semibold"><ChainDot :chain="String(record._chain_name ?? '')" small />{{ network }}</dd>
        </div>
        <div>
          <dt>Time</dt>
          <dd class="font-semibold s-num">{{ at }}</dd>
        </div>
        <div v-for="party in facts.parties" :key="party.label">
          <dt>{{ party.label }}</dt>
          <dd>
            <span
              :title="party.full || undefined"
              class="truncate"
              :class="party.full ? 'font-semibold s-num' : 's-muted'"
              >{{ party.value }}</span
            >
            <CopyValue v-if="party.full" :value="party.full" :what="`${party.label.toLowerCase()} address`" icon />
          </dd>
        </div>
      </dl>

      <div class="ledger-more-wrap">
        <h3 class="m-0 text-sm">
          <button
            type="button"
            class="s-row ledger-more"
            :aria-expanded="more ? 'true' : 'false'"
            aria-controls="payment-more"
            @click="more = !more"
          >
            <span>Details</span>
            <svg
              width="16"
              height="16"
              viewBox="0 0 24 24"
              fill="none"
              stroke="#9AA7B4"
              stroke-width="2"
              stroke-linecap="round"
              stroke-linejoin="round"
              aria-hidden="true"
              class="flex-none"
            >
              <path :d="more ? 'M6 14.5l6-6 6 6' : 'M6 9.5l6 6 6-6'" />
            </svg>
          </button>
        </h3>
        <dl v-if="more" id="payment-more" class="ledger-facts ledger-drawer-in ledger-details">
          <div v-for="row in facts.details" :key="row.label">
            <dt>{{ row.label }}</dt>
            <dd class="s-num">
              <span :title="row.copy" class="font-semibold">{{ row.value }}</span>
              <CopyValue v-if="row.copy" :value="row.copy" :what="row.what" icon />
            </dd>
          </div>
          <div v-for="(row, at) in flowRows" :key="`flow-${at}`">
            <dt>{{ row.label }}</dt>
            <dd class="s-num">
              <span v-if="row.note" class="s-muted ledger-note">{{ row.note }}</span>
              <span :class="row.muted ? 's-muted' : 'font-semibold'">{{ row.value }}</span>
            </dd>
          </div>
        </dl>
      </div>
    </template>
  </dialog>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";
import { useCoreStore } from "@/stores/core";
import ChainDot from "./ChainDot.vue";
import CopyValue from "./CopyValue.vue";
import ProgressDots from "./ProgressDots.vue";
import StatusMark from "./StatusMark.vue";
import { can } from "../shared/can";
import { flowFacts, readBitcoinFlow, type FlowFact } from "../shared/bitcoinFlow";
import { networkTitle } from "../shared/chainHue";
import { formatConsoleUtc } from "../shared/consoleDate";
import { formatAssetAmount } from "../shared/exactDecimal";
import { paymentFacts, recordLinks } from "../lib/ledgerQuery";

// record: the payment shown, null while closed; customerRow: off on the customer's own page.
const props = withDefaults(defineProps<{ record: Record<string, unknown> | null; customerRow?: boolean }>(), {
  customerRow: true,
});
const emit = defineEmits<{ (e: "close"): void }>();

const core = useCoreStore();
const dialog = ref<HTMLDialogElement | null>(null);
const more = ref(false);
const menu = ref(false);
const flowRows = ref<FlowFact[]>([]);

const facts = computed(() =>
  paymentFacts(props.record ?? {}, {
    sender: can(core.adminUser, "field:payments.sender_address"),
    deposit: can(core.adminUser, "field:payments.deposit_address"),
  }),
);
const amount = computed(() => formatAssetAmount(props.record?.amount));
const network = computed(() => networkTitle(props.record?._chain_name, props.record?._chain_network));
const at = computed(() => formatConsoleUtc(props.record?.event_time) || "—");
const links = computed(() => recordLinks(props.record ?? {}, (key) => can(core.adminUser, key)));
const customerHref = computed(() => links.value.customer);
// The on-chain record is the same id on Transactions, which a merchant does not have.
const actions = computed(() => [
  ...(links.value.explorer ? [{ label: "View on explorer", href: links.value.explorer, external: true }] : []),
  ...(links.value.record ? [{ label: "On-chain record", href: links.value.record, external: false }] : []),
]);

function leave(event: FocusEvent) {
  if (!(event.currentTarget as HTMLElement).contains(event.relatedTarget as Node | null)) menu.value = false;
}

// A Bitcoin payment's inputs and outputs, read once its Details open: the read asks the node.
let request: AbortController | undefined;
watch(
  () => [more.value, props.record?.id] as const,
  async ([open, id]) => {
    request?.abort();
    flowRows.value = [];
    if (!open || !id || props.record?._chain_code !== "bitcoin") return;
    const controller = new AbortController();
    request = controller;
    try {
      const flow = await readBitcoinFlow(
        "payments",
        String(id),
        AbortSignal.any([controller.signal, AbortSignal.timeout(30000)]),
      );
      if (flow.supported && flow.retryable !== false) flowRows.value = flowFacts(flow);
    } catch {
      if (!controller.signal.aborted)
        flowRows.value = [{ label: "Inputs and outputs", value: "Unavailable", note: "", muted: true }];
    }
  },
);

// Opened as a modal, so the page behind it is inert; another payment starts with its Details closed.
function sync() {
  if (props.record?.id && !dialog.value?.open) dialog.value?.showModal();
  if (!props.record?.id && dialog.value?.open) dialog.value.close();
}
watch(
  () => props.record?.id,
  (id, before) => {
    if (id !== before) {
      more.value = false;
      menu.value = false;
    }
    sync();
  },
  { flush: "post" },
);
onMounted(sync);
onBeforeUnmount(() => request?.abort());
</script>
