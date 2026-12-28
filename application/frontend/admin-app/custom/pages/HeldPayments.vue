<template>
  <main class="console-page" :aria-busy="loading ? 'true' : 'false'">
    <LiveUpdates :topics="['payouts']" @change="load" />
    <PageHeader title="Held payments" />
    <div class="console-stack">
      <p v-if="!mayRead" role="alert" class="s-card s-muted ledger-ask ledger-ask-list">
        Your role cannot read held payments.
      </p>
      <p v-else-if="!loaded && !error" role="status" class="s-card s-muted ledger-ask ledger-ask-list">Loading…</p>
      <div v-else-if="!loaded" role="alert" class="s-card ledger-ask ledger-ask-list ledger-failed">
        <p>
          <StatusMark tone="bad" icon="failed" quiet="" /><span><span class="sr-only">Error: </span>{{ error }}</span>
        </p>
        <button type="button" class="s-btn" @click="load">Try again</button>
      </div>
      <section v-else aria-label="Held payments" class="s-card">
        <div class="ledger-held-filter"><Segmented v-model="filter" label="Status" :options="HELD_FILTERS" /></div>
        <div class="ledger-scroll">
          <div role="table" aria-label="Held payments" class="ledger-table ledger-held">
            <div role="rowgroup">
              <div role="row" class="ledger-grid ledger-head">
                <span role="columnheader">Since</span>
                <span role="columnheader">Customer</span>
                <span role="columnheader">Network</span>
                <span role="columnheader">Status</span>
                <span role="columnheader" class="s-end">Amount</span>
                <span role="columnheader"><span class="sr-only">Answer</span></span>
              </div>
            </div>
            <div role="rowgroup">
              <div v-for="row in rows" :key="row.id" role="row" class="ledger-grid ledger-row">
                <span role="cell" class="ledger-when s-muted" :title="row.at">{{ row.ago }}</span>
                <span role="cell" class="ledger-a truncate">{{ row.customer }}</span>
                <span role="cell" class="ledger-b ledger-net"
                  ><ChainDot :chain="row.chain" small /><span class="truncate">{{ row.network }}</span></span
                >
                <span role="cell" class="ledger-d"
                  ><StatusMark :tone="row.tone" :icon="row.icon" :word="row.word" /><span
                    v-if="row.why"
                    class="ledger-held-why"
                    >{{ row.why }}</span
                  ></span
                >
                <span role="cell" class="ledger-c ledger-amount-cell">{{ row.sum }}</span>
                <span role="cell" class="ledger-held-act">
                  <template v-if="mayAnswer && row.answerable">
                    <ReasonDoor
                      label="Release"
                      title="Release this payment?"
                      :path="`/held-payments/${row.id}/release`"
                      :body="{ status: row.status }"
                      :facts="row.facts"
                      :note="releaseNote(row.reason)"
                      confirm="Release"
                      done="Released"
                      :refusals="HELD_REFUSALS"
                      @done="load"
                      @refused="load"
                      @toggle="hold"
                    />
                    <ReasonDoor
                      v-if="row.status === 'waiting'"
                      label="Send…"
                      title="Send this payment to an address?"
                      :path="`/held-payments/${row.id}/send`"
                      :body="{ status: row.status, address, tag }"
                      :facts="row.facts"
                      :note="sendNote(row)"
                      :what="sendText(row, address.trim(), tag)"
                      :unready="address.trim() === ''"
                      confirm="Send"
                      done="On its way"
                      :refusals="HELD_REFUSALS"
                      @done="load"
                      @refused="load"
                      @toggle="hold"
                    >
                      <template #choice>
                        <label class="block">
                          <span class="s-muted mb-1 block">Address</span>
                          <input
                            v-model="address"
                            class="s-field"
                            type="text"
                            autocomplete="off"
                            spellcheck="false"
                            autofocus
                          />
                        </label>
                        <label v-if="usesDestinationTag(row.chain)" class="block">
                          <span class="s-muted mb-1 block">Destination tag, if it has one</span>
                          <input v-model="tag" class="s-field" type="text" inputmode="numeric" autocomplete="off" />
                        </label>
                      </template>
                    </ReasonDoor>
                    <ReasonDoor
                      v-else-if="row.destination"
                      label="Approve…"
                      title="Send this payment to this address?"
                      :path="`/held-payments/${row.id}/send`"
                      :body="{ status: row.status, address: row.destination.address, tag: row.destination.tag }"
                      :facts="row.facts"
                      :note="sendNote(row)"
                      :what="sendText(row, row.destination.address, row.destination.tag)"
                      confirm="Send"
                      done="On its way"
                      :refusals="HELD_REFUSALS"
                      @done="load"
                      @refused="load"
                      @toggle="hold"
                    />
                  </template>
                </span>
              </div>
            </div>
          </div>
        </div>
        <p v-if="error" role="alert" class="ledger-empty s-bad">{{ error }}</p>
        <p v-else-if="rows.length === 0" role="status" class="ledger-empty">No held payments</p>
        <LedgerPager
          v-if="rows.length > 0"
          :range="range"
          :first="cursors.length === 1"
          :last="next === null"
          @go="turn"
        />
      </section>
    </div>
  </main>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { useCoreStore } from "@/stores/core";
import ChainDot from "../components/ChainDot.vue";
import LedgerPager from "../components/LedgerPager.vue";
import LiveUpdates from "../components/LiveUpdates.vue";
import PageHeader from "../components/PageHeader.vue";
import ReasonDoor from "../components/ReasonDoor.vue";
import Segmented from "../components/Segmented.vue";
import StatusMark from "../components/StatusMark.vue";
import { shortAddress } from "../shared/addressDisplay";
import { consoleGet } from "../shared/api";
import { can } from "../shared/can";
import { formatAssetAmount } from "../shared/exactDecimal";
import {
  HELD_FILTERS,
  HELD_PAGE,
  HELD_REFUSALS,
  heldRow,
  releaseNote,
  sendLess,
  type HeldPage,
  type HeldPayment,
} from "../shared/heldPayments";
import { APPROVE_PAYOUT_DOOR } from "../shared/payoutApproval";
import { usesDestinationTag } from "../shared/withdrawalForm";

// The routes enforce the keys; here they only decide what is drawn and asked for.
const core = useCoreStore();
const mayRead = computed(() => can(core.adminUser, "withdrawals:list"));
const mayAnswer = computed(() => can(core.adminUser, APPROVE_PAYOUT_DOOR));

const filter = ref("all");
const payments = ref<HeldPayment[]>([]);
// The cursor of each page read so far; the last is the page shown.
const cursors = ref<string[]>([""]);
const next = ref<string | null>(null);
const loaded = ref(false);
const loading = ref(false);
const error = ref("");
const now = ref(Date.now());
const address = ref("");
const tag = ref("");

const sendNote = (row: HeldPayment) =>
  `It is sent once, straight from the customer's address${sendLess(row)}. The payout limits do not apply. This cannot be taken back.`;
const sendText = (row: HeldPayment & { sum: string }, to: string, tagged: string | number | null) =>
  `Send ${row.sum}${sendLess(row)}${sendLess(row) && ","} to ${to}${tagged === null || tagged === "" ? "" : `, tag ${tagged}`}`;

const rows = computed(() =>
  payments.value.map((payment) => {
    const row = heldRow(payment, now.value);
    const { destination } = payment;
    return {
      ...row,
      sum: `${formatAssetAmount(payment.amount, 18).text} ${payment.symbol}`,
      facts: [
        { k: "Amount", v: `${formatAssetAmount(payment.amount, 18).text} ${payment.symbol}` },
        { k: "Customer", v: payment.customer },
        { k: "Network", v: row.network },
        { k: "Payment", v: shortAddress(payment.tx_hash), href: payment.tx_url ?? undefined },
        ...(payment.reason ? [{ k: "Why it waits", v: row.why }] : []),
        ...(destination ? [{ k: "To", v: destination.address }] : []),
        ...(destination && destination.tag !== null ? [{ k: "Tag", v: String(destination.tag) }] : []),
      ],
    };
  }),
);
const range = computed(() => {
  const first = (cursors.value.length - 1) * HELD_PAGE + 1;
  return `${first}–${first + rows.value.length - 1}`;
});

let again = false;
let answering = false;
// An open dialog keeps its row: what changed meanwhile is read once it closes.
function hold(open: boolean) {
  answering = open;
  if (open) {
    address.value = "";
    tag.value = "";
  } else if (again) {
    again = false;
    void load();
  }
}

// One page; a change while a read is out reads once more after it.
async function load() {
  if (!mayRead.value) return;
  if (loading.value || answering) {
    again = true;
    return;
  }
  loading.value = true;
  const query = new URLSearchParams({ filter: filter.value, cursor: cursors.value[cursors.value.length - 1] });
  try {
    const page = await consoleGet<HeldPage>(`/held-payments?${query}`);
    if (answering) {
      again = true;
      return;
    }
    now.value = Date.now();
    payments.value = page.rows;
    next.value = page.next;
    error.value = "";
    loaded.value = true;
  } catch (failure) {
    error.value = failure instanceof Error ? failure.message : "Held payments could not be read";
  } finally {
    loading.value = false;
  }
  if (again && !answering) {
    again = false;
    await load();
  }
}

watch(filter, () => {
  cursors.value = [""];
  void load();
});

function turn(step: number) {
  if (step === 1 && next.value !== null) cursors.value = [...cursors.value, next.value];
  else if (step === -1 && cursors.value.length > 1) cursors.value = cursors.value.slice(0, -1);
  else return;
  void load();
}

onMounted(() => void load());
</script>
