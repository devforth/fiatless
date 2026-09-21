<template>
  <aside v-if="failedCount !== null && failedCount > 0" class="mb-4 flex flex-wrap items-center justify-between gap-3 rounded-md border border-pillWarningEdge bg-pillWarningFill px-4 py-3 text-sm text-consoleText" aria-label="Payouts needing attention">
    <p><strong class="font-semibold text-consoleWarning">{{ failedCount }} failed {{ failedCount === 1 ? 'payout needs' : 'payouts need' }} an operator.</strong> Check the chain proof and failure reason before retrying.</p>
    <button type="button" class="shrink-0 text-xs font-semibold text-consoleLink hover:underline" @click="showFailed">Show only these {{ failedCount }}</button>
  </aside>
  <p v-else-if="error" role="status" class="mb-4 text-xs text-consoleTextDim">{{ error }}</p>
</template>

<script setup lang="ts">
import { onMounted, ref } from "vue";
import { callAdminForthApi } from "@/utils";
import { useAdminforth } from "@/adminforth";
import { AdminForthFilterOperators } from "@/types/Common";

const { list } = useAdminforth();
const failedCount = ref<number | null>(null);
const error = ref("");
const failedFilter = { field: "status", operator: AdminForthFilterOperators.EQ, value: "failed" };
function showFailed() { list.updateFilter(failedFilter); }

onMounted(async () => {
  try {
    // The ordinary resource endpoint applies the same permissions and hooks as
    // the list. Its total is authoritative; a page length is not a total.
    const result = await callAdminForthApi({ path: "/get_resource_data", method: "POST", body: {
      resourceId: "withdrawals", source: "list", limit: 1, offset: 0,
      filters: [failedFilter], sort: [],
    } });
    if (result.error || !Number.isFinite(Number(result.total))) throw new Error();
    failedCount.value = Number(result.total);
  } catch {
    error.value = "Attention summary unavailable. Use the Status filter to review failed payouts.";
  }
});
</script>
