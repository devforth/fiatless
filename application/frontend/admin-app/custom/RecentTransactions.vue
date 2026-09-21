<template>
  <!-- The show page's injected area inherits a dim default in dark mode; the
       panel names its own text colour so headings and cells read. -->
  <section class="mt-6 space-y-3 text-consoleText" aria-labelledby="recent-transactions-heading">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div>
        <h2 id="recent-transactions-heading" class="text-lg font-semibold text-consoleText">
          Recent transactions
        </h2>
        <p class="text-sm text-consoleTextDim">
          The newest {{ LIMIT }} by block time<span v-if="total !== null">, of {{ total }}</span>.
        </p>
      </div>
      <a
        v-if="href"
        :href="href"
        class="rounded-lg border border-consoleLine px-3 py-2 text-sm font-medium text-consoleText hover:bg-consoleRaised border-consoleLineStrong hover:bg-consoleSurface"
      >
        View all transactions
      </a>
    </div>

    <Skeleton v-if="loading" class="h-24 w-full" />
    <p v-else-if="error" role="alert" class="text-sm text-consoleNegative">{{ error }}</p>
    <p v-else-if="rows.length === 0" class="text-sm text-consoleTextDim">
      No transactions yet.
    </p>
    <div v-else class="overflow-x-auto">
      <table class="w-full text-left text-sm text-consoleText" aria-labelledby="recent-transactions-heading">
        <thead class="text-xs uppercase text-consoleTextDim">
          <tr>
            <th scope="col" class="py-2 pr-4">Time</th>
            <th scope="col" class="py-2 pr-4 text-right">Amount</th>
            <th scope="col" class="py-2 pr-4">Transaction</th>
            <th scope="col" class="py-2">Confirmation</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in rows" :key="String(row.id)" class="border-t border-consoleLine">
            <td class="whitespace-nowrap py-2 pr-4 text-consoleTextDim">
              {{ formatConsoleDateTime(row.event_time) }}
            </td>
            <td class="py-2 pr-4">
              <div class="whitespace-nowrap text-right tabular-nums" :title="amountOf(row).exact">
                <span
                  class="font-medium"
                  :class="isCredit(row) ? 'text-consolePositive' : 'text-consoleText'"
                >
                  {{ isCredit(row) ? "+" : "" }}{{ amountOf(row).text
                  }}<span v-if="amountOf(row).truncated" aria-hidden="true">…</span>
                </span>
                <span class="ml-1 text-xs font-normal text-consoleTextDim">{{ row.symbol }}</span>
              </div>
            </td>
            <td class="py-2 pr-4">
              <a :href="showHref(row)" class="font-mono text-xs text-consoleLink hover:underline">
                {{ shortHash(row.tx_hash) }}
              </a>
            </td>
            <td class="py-2">
              <span
                class="inline-flex items-center gap-1.5 whitespace-nowrap rounded-full border px-2.5 py-0.5 text-xs font-semibold"
                :class="stateOf(row).pill"
                :title="stateOf(row).title"
              >
                <span class="h-1.5 w-1.5 shrink-0 rounded-full" :class="stateOf(row).dot" aria-hidden="true" />
                {{ stateOf(row).label }}
                <span v-if="stateOf(row).detail" class="font-normal tabular-nums opacity-80">({{ stateOf(row).detail }})</span>
              </span>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
  </section>
</template>

<script setup lang="ts">
import { onMounted, ref } from "vue";
import { Skeleton } from "@/afcl";
import { callAdminForthApi } from "@/utils";

import { CONSOLE_BASE_URL, transactionsHref } from "./consoleUrl";
import { formatAssetAmount, isPositiveExactDecimal } from "./exactDecimal";
import { formatConsoleDateTime } from "./consoleDate";
import { transactionStateSummary } from "./transactionState";

// The newest transactions of whatever record this show page is about: a
// wallet's own movements, or everything on one blockchain. `meta.field` is the
// column to filter on, so one panel serves both pages and there is one place
// where the shape of a transaction row is decided.
//
// The rows come from AdminForth's own list endpoint rather than a console
// route of our own, which is what makes the network-mode fence apply here too:
// /get_resource_data runs hooks.list.beforeDatasourceRequest
// (resources/wallet_transactions.ts), and a bespoke endpoint would not.
const props = defineProps<{
  record: Record<string, unknown>;
  resource?: unknown;
  adminUser?: unknown;
  meta?: { field?: string };
}>();

const LIMIT = 5;

const rows = ref<Record<string, unknown>[]>([]);
const total = ref<number | null>(null);
const loading = ref(true);
const error = ref("");
const href = ref("");

const amountOf = (row: Record<string, unknown>) => formatAssetAmount(row.wallet_amount);
const isCredit = (row: Record<string, unknown>) => isPositiveExactDecimal(row.wallet_amount);
const stateOf = (row: Record<string, unknown>) => transactionStateSummary(row);

const showHref = (row: Record<string, unknown>) =>
  `${CONSOLE_BASE_URL}/resource/wallet_transactions/show/${encodeURIComponent(String(row.id))}`;

/** Enough hash to recognise a transaction, not enough to wrap the column. */
function shortHash(value: unknown): string {
  const hash = typeof value === "string" ? value : "";
  if (hash.length <= 18) return hash || "—";
  return `${hash.slice(0, 10)}…${hash.slice(-6)}`;
}

onMounted(async () => {
  const field = props.meta?.field;
  const id = props.record?.id;
  if (!field || typeof id !== "string" || id.length === 0) {
    // A panel that cannot name its filter would otherwise list every wallet's
    // transactions under one record's heading.
    error.value = "Recent transactions are unavailable";
    loading.value = false;
    return;
  }
  href.value = transactionsHref({ [field]: id });
  try {
    const answer = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: {
        source: "list",
        resourceId: "wallet_transactions",
        limit: LIMIT,
        offset: 0,
        filters: [{ field, operator: "eq", value: id }],
        sort: [{ field: "event_time", direction: "desc" }],
      },
    });
    if (!answer || answer.error) {
      error.value = answer?.error || "Recent transactions are unavailable";
      return;
    }
    rows.value = Array.isArray(answer.data) ? answer.data : [];
    total.value = typeof answer.total === "number" ? answer.total : null;
  } catch (cause: unknown) {
    console.error(`recent transactions failed: ${cause instanceof Error ? cause.message : String(cause)}`);
    error.value = "Recent transactions are unavailable";
  } finally {
    loading.value = false;
  }
});
</script>
