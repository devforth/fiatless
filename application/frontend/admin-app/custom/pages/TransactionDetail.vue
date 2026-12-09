<template>
  <main class="console-page" :aria-busy="loading ? 'true' : 'false'">
    <LiveUpdates :topics="['transactions']" @change="load" />
    <PageHeader :title="view.title" :kind="record && view.hash ? kind : ''">
      <template v-if="explorer" #actions>
        <a :href="explorer" target="_blank" rel="noopener noreferrer" class="s-btn ledger-explorer">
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
            <path d="M14 4h6v6M20 4l-9 9M18 14v5a1 1 0 0 1-1 1H5a1 1 0 0 1-1-1V7a1 1 0 0 1 1-1h5" />
          </svg>
          Explorer
        </a>
      </template>
    </PageHeader>
    <div class="console-stack">
      <p v-if="!mayRead" role="alert" class="s-card s-muted ledger-ask">
        Your role cannot read this {{ kind.toLowerCase() }}.
      </p>
      <p v-else-if="missing" role="alert" class="s-card ledger-ask font-semibold">
        <StatusMark tone="bad" icon="failed" quiet="" /><span
          ><span class="sr-only">Error: </span>{{ kind }} not found</span
        >
      </p>
      <div v-else-if="error && !record" role="alert" class="s-card ledger-ask ledger-failed">
        <p>
          <StatusMark tone="bad" icon="failed" quiet="" /><span><span class="sr-only">Error: </span>{{ error }}</span>
        </p>
        <button type="button" class="s-btn" @click="load">Try again</button>
      </div>
      <p v-else-if="!record" role="status" class="s-card s-muted ledger-ask">Loading…</p>
      <div v-else class="s-card overflow-hidden">
        <div class="s-tile ledger-tx-top">
          <div class="ledger-amount-row">
            <p class="s-figure ledger-amount"><span class="sr-only">Amount: </span>{{ view.amount }}</p>
            <ProgressDots v-if="view.mark.steps.length" label="Progress" :steps="view.mark.steps" />
          </div>
          <p class="ledger-status" :class="`s-${view.mark.tone}`">
            <StatusMark :tone="view.mark.tone" :icon="view.mark.icon" quiet="" />
            <span class="font-semibold"><span class="sr-only">Status: </span>{{ view.mark.word }}</span>
          </p>
        </div>

        <dl class="ledger-dgrid ledger-tx-facts">
          <div v-for="party in view.parties" :key="party.label">
            <dt>{{ party.label }}</dt>
            <dd>
              <button
                v-if="party.label === 'From' && inputs"
                type="button"
                class="s-link ledger-inputs"
                @click="showInputs"
              >
                {{ inputs }}
              </button>
              <template v-else>
                <span
                  :title="party.full || undefined"
                  class="truncate"
                  :class="party.full ? 'font-semibold s-num' : 's-muted'"
                  >{{ party.value }}</span
                >
                <span v-if="party.ours" class="ledger-chip">Ours</span>
                <CopyValue v-if="party.full" :value="party.full" :what="`${party.label.toLowerCase()} address`" icon />
              </template>
            </dd>
          </div>
          <div v-if="payment">
            <dt>Customer</dt>
            <dd>
              <RouterLink v-if="customerHref" :to="customerHref" class="s-link"
                >{{ record.customer
                }}<svg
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
                  <path d="M9.5 6l6 6-6 6" /></svg
              ></RouterLink>
              <span v-else class="font-semibold">{{ record.customer }}</span>
            </dd>
          </div>
          <div>
            <dt>Network</dt>
            <dd class="font-semibold">
              <ChainDot :chain="String(record._chain_name ?? '')" small />
              <RouterLink v-if="networkHref" :to="networkHref" class="s-link"
                >{{ network
                }}<svg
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
                  <path d="M9.5 6l6 6-6 6" /></svg
              ></RouterLink>
              <span v-else>{{ network }}</span>
            </dd>
          </div>
          <div>
            <dt>Time</dt>
            <dd class="font-semibold s-num">{{ view.at || "—" }}</dd>
          </div>
          <div v-if="view.block">
            <dt>Block</dt>
            <dd class="font-semibold s-num">{{ view.block }}</dd>
          </div>
          <div v-if="view.mark.confirmations">
            <dt>Confirmations</dt>
            <dd class="font-semibold s-num">{{ view.mark.confirmations }}</dd>
          </div>
        </dl>

        <div class="ledger-more-wrap">
          <h2 class="m-0 text-sm">
            <button
              type="button"
              class="s-row ledger-more"
              :aria-expanded="evidence ? 'true' : 'false'"
              aria-controls="tx-evidence"
              @click="opened = !evidence"
            >
              <span>Evidence</span>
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
                <path :d="evidence ? 'M6 14.5l6-6 6 6' : 'M6 9.5l6 6 6-6'" />
              </svg>
            </button>
          </h2>
          <!-- v-show: a Bitcoin transaction's inputs are read with the page, so From can count them. -->
          <div v-show="evidence" id="tx-evidence" class="ledger-evidence">
            <dl v-if="view.hash" class="ledger-hash">
              <div>
                <dt>Hash</dt>
                <dd>
                  <span class="font-semibold ledger-hash-value">{{ view.hash }}</span><CopyValue
                    :value="view.hash"
                    what="hash"
                    icon
                  />
                </dd>
              </div>
            </dl>
            <dl class="ledger-dgrid">
              <div v-if="fee">
                <dt>Fee</dt>
                <dd :class="fee === 'Withheld' ? 's-muted' : 'font-semibold s-num'">{{ fee }}</dd>
              </div>
              <div v-for="id in view.ids" :key="id.label">
                <dt>{{ id.label }}</dt>
                <dd>
                  <span :title="id.copy" class="font-semibold s-num">{{ id.value }}</span><CopyValue
                    :value="id.copy ?? ''"
                    :what="id.label"
                    icon
                  />
                </dd>
              </div>
            </dl>
            <BitcoinTransactionFlow
              v-if="bitcoin"
              v-model:unit="unit"
              bare
              :record="record"
              :resource="flowResource"
              :ours="ours"
              @flow="flow = $event"
            />
          </div>
        </div>
      </div>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, ref } from "vue";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import BitcoinTransactionFlow from "../components/BitcoinTransactionFlow.vue";
import ChainDot from "../components/ChainDot.vue";
import CopyValue from "../components/CopyValue.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import PageHeader from "../components/PageHeader.vue";
import ProgressDots from "../components/ProgressDots.vue";
import StatusMark from "../components/StatusMark.vue";
import { can } from "../shared/can";
import { flowFee, type BitcoinFlow } from "../shared/bitcoinFlow";
import { networkTitle } from "../shared/chainHue";
import { recordLinks, transactionView } from "../lib/ledgerQuery";
import { setPageTitle } from "../lib/pageTitle";

// One layout for /resource/wallet_transactions/show/:id and /resource/payments/show/:id; a payment's id is its movement's.
const route = useRoute();
const core = useCoreStore();
const resourceId = route.meta.resourceId === "payments" ? "payments" : "wallet_transactions";
const payment = resourceId === "payments";
const kind = payment ? "Payment" : "Transaction";
// One object for the page's life: BitcoinTransactionFlow reads the node again whenever its props change identity.
const flowResource = { resourceId };
onMounted(() => setPageTitle(kind));
const mayRead = computed(() => can(core.adminUser, `${resourceId}:show`));
const keys = computed(() => ({
  from: can(core.adminUser, `field:${resourceId}.sender_address`),
  to: can(core.adminUser, `field:${resourceId}.${payment ? "deposit_address" : "recipient_address"}`),
  own: can(core.adminUser, "field:wallets.address"),
}));

const record = ref<Record<string, any> | null>(null);
const missing = ref(false);
const loading = ref(false);
const error = ref("");
const opened = ref<boolean | null>(null);
const flow = ref<BitcoinFlow | null>(null);
const unit = ref<"BTC" | "sat">("BTC");

const view = computed(() => transactionView(record.value ?? {}, resourceId, keys.value));
const bitcoin = computed(() => record.value?._chain_code === "bitcoin");
// Bitcoin opens its Evidence (where its inputs and outputs are drawn) until the reader closes it, on every network.
const evidence = computed(() => opened.value ?? bitcoin.value);
const links = computed(() => recordLinks(record.value ?? {}, (key) => can(core.adminUser, key)));
const explorer = computed(() => links.value.explorer);
const network = computed(() => networkTitle(record.value?._chain_name, record.value?._chain_network));
const networkHref = computed(() => links.value.network);
const customerHref = computed(() => links.value.customer);
// The addresses this record names as ours; the flow marks them in its lists.
const ours = computed(() => view.value.parties.filter((party) => party.ours && party.full).map((party) => party.full));
// A Bitcoin credit's sender is its inputs: From counts them and opens them, under the inputs' key.
const inputs = computed(() => {
  const read = flow.value;
  if (
    !bitcoin.value ||
    !view.value.credit ||
    !keys.value.from ||
    !read ||
    read.status !== "available" ||
    !read.inputs_visible
  )
    return "";
  return `${read.inputs.length} ${read.inputs.length === 1 ? "input" : "inputs"}`;
});
// On Bitcoin the fee is what the inputs leave over the outputs, in the unit picked, under both sides' keys; elsewhere the
// recorded fee.
const fee = computed(() => (bitcoin.value ? flowFee(flow.value, keys.value, unit.value) : null) ?? view.value.fee);

async function showInputs() {
  opened.value = true;
  await nextTick();
  document.getElementById("bitcoin-flow-title")?.closest("section")?.scrollIntoView({ block: "start" });
}

let again = false;
async function load() {
  if (!mayRead.value) return;
  // A change during a read may have missed it: read once more after.
  if (loading.value) {
    again = true;
    return;
  }
  loading.value = true;
  try {
    const result = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: {
        resourceId,
        source: "show",
        limit: 1,
        offset: 0,
        filters: [{ field: "id", operator: "eq", value: String(route.params.id ?? "") }],
        sort: [],
      },
    });
    if (!result || result.error || !Array.isArray(result.data)) throw new Error(result?.error);
    missing.value = !result.data[0];
    // Updated in place, same object: see flowResource.
    if (result.data[0] && record.value) Object.assign(record.value, result.data[0]);
    else if (result.data[0]) record.value = result.data[0];
    error.value = "";
  } catch {
    // A failed re-read keeps the last one on screen.
    if (!record.value) error.value = `${kind} could not be read`;
  } finally {
    loading.value = false;
  }
  if (again) {
    again = false;
    await load();
  }
}

onMounted(load);
</script>
