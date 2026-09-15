<template>
  <a
    v-if="explorerUrl"
    :href="explorerUrl"
    target="_blank"
    rel="noopener noreferrer"
    :title="full"
    class="flex min-w-0 items-center gap-1 font-mono text-xs leading-none text-blue-700 hover:underline dark:text-blue-400"
    @click.stop
  >
    <span class="truncate leading-none">{{ short }}</span>
    <svg viewBox="0 0 24 24" class="h-3 w-3 shrink-0 opacity-70" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
      <path d="M14 4h6v6" stroke-linecap="round" stroke-linejoin="round" />
      <path d="M20 4 11 13" stroke-linecap="round" />
      <path d="M18 14v4.5A1.5 1.5 0 0 1 16.5 20h-11A1.5 1.5 0 0 1 4 18.5v-11A1.5 1.5 0 0 1 5.5 6H10" stroke-linecap="round" />
    </svg>
  </a>
  <span v-else :title="full" class="flex min-w-0 items-center font-mono text-xs leading-none text-gray-500 dark:text-gray-400">{{ short || "—" }}</span>
</template>

<script setup lang="ts">
import { computed } from "vue";
import type {
  AdminForthResourceColumnCommon,
  AdminForthResourceCommon,
  AdminUser,
} from "@/types/Common";

import { EXPLORER_TX_ANNOTATION } from "./addressDisplay";
import { shortAddress } from "./addressDisplay";

// The transaction hash, short, linking out to the chain's own explorer.
//
// The URL is built server-side (resources/wallet_transactions.ts), because the
// spelling each explorer wants differs per family and the stored "0x"+hex form
// is right for only one of them. A row whose chain has no usable template
// renders plain text: a hash is worth reading even when it is not worth
// clicking.
//
// `@click.stop` because the list row is itself clickable -- without it, opening
// the explorer would also navigate the console to the record behind it.
const props = defineProps<{
  column: AdminForthResourceColumnCommon;
  record: Record<string, unknown>;
  meta?: unknown;
  resource: AdminForthResourceCommon;
  adminUser?: AdminUser;
}>();

const full = computed(() => {
  const value = props.record[props.column.name];
  return typeof value === "string" ? value : "";
});
const short = computed(() => shortAddress(full.value));
const explorerUrl = computed(() => {
  const url = props.record[EXPLORER_TX_ANNOTATION];
  return typeof url === "string" && url.length > 0 ? url : "";
});
</script>
