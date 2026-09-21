<template>
  <!-- Right-aligned inside a measure of its own: the list column is narrower
       than this cap, so the column is unchanged, while the show page stops
       flinging the amount to the far edge of a 1,399px value cell. -->
  <div
    class="console-figure max-w-[16rem] whitespace-nowrap text-right tabular-nums"
    :title="amount.exact"
  >
    <!-- The SIGN carries the direction; the colour only reinforces it.
         This cell used to paint every debit in the failure colour, so every
         payout the console ever made — the product working exactly as
         intended — was rendered in the same red as a reverted transaction and
         a stuck withdrawal. A debit is ordinary, so it takes the ordinary text
         colour and says what it is with a minus sign. -->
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
