<template>
  <!-- Right-aligned tabular mono, so decimal points line up down the column.
       That alignment is the whole reason this cell exists: a column of
       proportional left-aligned amounts cannot be compared by eye, and
       comparing amounts by eye is what a payout queue is read for. -->
  <div class="console-figure text-[13px]" :title="amount.exact">
    <span class="text-consoleText"
      >{{ amount.text
      }}<!-- The ellipsis is amber and its own span. A cut figure and a whole
             one used to differ by one grey dot. --><span
        v-if="amount.truncated"
        class="text-consoleWarning"
        aria-hidden="true"
      >…</span></span>
    <!-- No asset symbol, deliberately.
         A withdrawal names its asset by chain_asset_id, and the console's
         database role holds no grant on chain_assets — "permission denied for
         table chain_assets". The chain is in its own column; inventing a
         symbol from the chain would be wrong for every token. -->
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type {
  AdminForthResourceColumnCommon,
  AdminForthResourceCommon,
  AdminUser,
} from "@/types/Common";

import { formatAssetAmount } from "./exactDecimal";

const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, unknown>;
  meta?: unknown;
  resource: AdminForthResourceCommon;
  adminUser?: AdminUser;
}>();

const amount = computed(() => formatAssetAmount(props.record[props.column.name]));
</script>
