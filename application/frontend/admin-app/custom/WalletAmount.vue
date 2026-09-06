<template>
  <div class="whitespace-nowrap text-right tabular-nums" :title="amount.exact">
    <span
      class="font-medium"
      :class="credit ? 'text-green-700 dark:text-green-400' : 'text-gray-900 dark:text-gray-100'"
    >
      {{ credit ? "+" : "" }}{{ amount.text
      }}<span v-if="amount.truncated" aria-hidden="true">…</span>
    </span>
    <span class="ml-1 text-xs font-normal text-gray-500 dark:text-gray-400">
      {{ record.symbol }}
    </span>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type {
  AdminForthResourceColumnCommon,
  AdminForthResourceCommon,
  AdminUser,
} from "@/types/Common";

import { formatAssetAmount, isPositiveExactDecimal } from "./exactDecimal";

// What this wallet gained or lost in one transaction. The value arrives signed
// and is printed exactly: never rounded up, never through a float, with the
// full value on the tooltip when the headline had to cut a tail.
const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, unknown>;
  meta?: unknown;
  resource: AdminForthResourceCommon;
  adminUser?: AdminUser;
}>();

const amount = computed(() => formatAssetAmount(props.record[props.column.name]));
const credit = computed(() => isPositiveExactDecimal(props.record[props.column.name]));
</script>
