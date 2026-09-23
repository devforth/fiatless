<template>
  <!-- The injected area defaults to a dim text colour in dark mode, so the panel names its own. -->
  <section class="mt-6 space-y-3 text-consoleText" :aria-labelledby="headingId">
    <LiveUpdates :topics="['transactions']" @change="load" />
    <div class="flex flex-wrap items-center justify-between gap-3">
      <h2 :id="headingId" class="text-lg font-semibold text-consoleText">{{ title }}</h2>
      <a
        v-if="href && rows.length > 0"
        :href="href"
        class="rounded-lg border border-consoleLineStrong px-3 py-2 text-sm font-medium text-consoleText hover:bg-consoleSurface"
      >
        {{ total !== null ? `View all ${total}` : "View all" }}
      </a>
    </div>

    <Skeleton v-if="loading" class="h-24 w-full" />
    <p v-else-if="error" role="alert" class="text-sm text-consoleNegative">{{ error }}</p>
    <p v-else-if="rows.length === 0" class="text-sm text-consoleTextDim">{{ payments ? "No payments yet." : "No transactions yet." }}</p>
    <div v-else class="overflow-x-auto">
      <table class="w-full text-left text-sm text-consoleText" :aria-labelledby="headingId">
        <thead class="text-xs uppercase text-consoleTextDim">
          <tr>
            <th scope="col" class="py-2 pr-4">Time</th>
            <th v-if="showCustomer" scope="col" class="py-2 pr-4">Customer</th>
            <th scope="col" class="py-2 pr-4 text-right">Amount</th>
            <th v-if="!payments" scope="col" class="py-2 pr-4">Transaction</th>
            <th scope="col" class="py-2">Status</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in rows" :key="String(row.id)" class="border-t border-consoleLine">
            <td class="whitespace-nowrap py-2 pr-4 text-consoleTextDim">
              <a :href="showHref(row)" class="hover:text-consoleLink hover:underline">{{ formatConsoleDateTime(row.event_time) }}</a>
            </td>
            <td v-if="showCustomer" class="py-2 pr-4">{{ row.customer }}</td>
            <td class="py-2 pr-4">
              <div class="whitespace-nowrap text-right tabular-nums" :title="amountOf(row).exact">
                <span class="font-medium" :class="isCredit(row) ? 'text-consolePositive' : 'text-consoleText'">
                  {{ isCredit(row) ? "+" : "" }}{{ amountOf(row).text
                  }}<span v-if="amountOf(row).truncated" aria-hidden="true">…</span>
                </span>
                <span class="ml-1 text-xs font-normal text-consoleTextDim">{{ row.symbol }}</span>
              </div>
            </td>
            <td v-if="!payments" class="py-2 pr-4">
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
import { computed, onMounted, ref, useId } from "vue";
import { Skeleton } from "@/afcl";
import { callAdminForthApi } from "@/utils";

import { CONSOLE_BASE_URL } from "./consoleUrl";
import { formatAssetAmount, isPositiveExactDecimal } from "./exactDecimal";
import { formatConsoleDateTime } from "./consoleDate";
import { transactionStateSummary } from "./transactionState";
import LiveUpdates from "./LiveUpdates.vue";

// Through AdminForth's own list endpoint, so the resource's network fence applies; a bespoke route would skip it.
// Injected on a show page (record + meta.field), or imported directly: payments without a field lists the newest.
const props = defineProps<{
  record?: Record<string, unknown>;
  resource?: unknown;
  adminUser?: unknown;
  meta?: { resourceId?: "wallet_transactions" | "payments"; field?: string; title?: string; limit?: number };
}>();

const resourceId = computed(() => props.meta?.resourceId ?? "wallet_transactions");
const payments = computed(() => resourceId.value === "payments");
// Filtered to one customer, the column would repeat the same name on every row.
const showCustomer = computed(() => payments.value && !props.meta?.field);
const title = computed(() => props.meta?.title ?? (payments.value ? "Recent payments" : "Recent transactions"));
const limit = computed(() => props.meta?.limit ?? 5);
const headingId = useId();

const rows = ref<Record<string, unknown>[]>([]);
const total = ref<number | null>(null);
const loading = ref(true);
const error = ref("");
const href = ref("");

const amountOf = (row: Record<string, unknown>) => formatAssetAmount(payments.value ? row.amount : row.wallet_amount);
const isCredit = (row: Record<string, unknown>) => isPositiveExactDecimal(payments.value ? row.amount : row.wallet_amount);
const stateOf = (row: Record<string, unknown>) => transactionStateSummary(row);

const showHref = (row: Record<string, unknown>) =>
  `${CONSOLE_BASE_URL}/resource/${resourceId.value}/show/${encodeURIComponent(String(row.id))}`;

function listHref(field: string | undefined, id: string | undefined): string {
  const query = field && id ? `?filter__${field}__eq=${encodeURIComponent(JSON.stringify(id))}` : "";
  return `${CONSOLE_BASE_URL}/resource/${resourceId.value}${query}`;
}

function shortHash(value: unknown): string {
  const hash = typeof value === "string" ? value : "";
  if (hash.length <= 18) return hash || "—";
  return `${hash.slice(0, 10)}…${hash.slice(-6)}`;
}

async function load(): Promise<void> {
  error.value = "";
  const field = props.meta?.field;
  const id = typeof props.record?.id === "string" && props.record.id.length > 0 ? props.record.id : undefined;
  const unfiltered = !field && payments.value;
  if (!unfiltered && (!field || !id)) {
    // Without a filter it would list every wallet's transactions under this record.
    error.value = "Unavailable";
    loading.value = false;
    return;
  }
  href.value = listHref(field, id);
  try {
    const answer = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: {
        source: "list",
        resourceId: resourceId.value,
        limit: limit.value,
        offset: 0,
        filters: field && id ? [{ field, operator: "eq", value: id }] : [],
        sort: [{ field: "event_time", direction: "desc" }],
      },
    });
    if (!answer || answer.error) {
      // A failed re-read keeps the last rows on screen.
      if (rows.value.length === 0) error.value = answer?.error || "Unavailable";
      return;
    }
    rows.value = Array.isArray(answer.data) ? answer.data : [];
    total.value = typeof answer.total === "number" ? answer.total : null;
  } catch (cause: unknown) {
    console.error(`recent ${resourceId.value} failed: ${cause instanceof Error ? cause.message : String(cause)}`);
    if (rows.value.length === 0) error.value = "Unavailable";
  } finally {
    loading.value = false;
  }
}

onMounted(load);
</script>
