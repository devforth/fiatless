<template>
  <span
    class="inline-flex items-center gap-1.5 whitespace-nowrap rounded-full border px-2.5 py-0.5 text-xs font-semibold"
    :class="badge.pill"
    :title="badge.title"
  >
    <span class="h-1.5 w-1.5 shrink-0 rounded-full" :class="badge.dot" aria-hidden="true" />
    {{ badge.label }}
    <span v-if="badge.detail" class="font-normal tabular-nums opacity-80">({{ badge.detail }})</span>
  </span>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type { AdminForthResourceColumnCommon, AdminForthResourceCommon, AdminUser } from "@/types/Common";

import { transactionStateSummary } from "../shared/transactionState";

const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, unknown>;
  meta?: unknown;
  resource: AdminForthResourceCommon;
  adminUser?: AdminUser;
}>();

// The whole record: progress lives in sibling columns, which a list request fetches whatever showIn says.
const badge = computed(() => transactionStateSummary(props.record));
</script>
