<template>
  <div
    class="console-figure max-w-[16rem] whitespace-nowrap text-right tabular-nums"
    :title="amount.exact"
  >
    <!-- The sign carries the direction; a debit is ordinary, so it is not painted as a failure. -->
    <span class="font-medium" :class="credit ? 'text-consolePositive' : 'text-consoleText'">
      {{ credit ? "+" : "" }}{{ amount.text
      }}<span
        v-if="amount.truncated"
        class="text-consoleWarning"
        :title="amount.exact"
      >…</span>
    </span>
    <span class="ml-1 text-xs font-normal text-consoleTextFaint">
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
