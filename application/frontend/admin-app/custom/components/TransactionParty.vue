<template>
  <a v-if="bitcoin" href="#bitcoin-flow-title" class="text-consoleLink hover:underline"
    >See transaction {{ column.name === "sender_address" ? "inputs" : "outputs" }}</a
  >
  <span v-else class="break-all">{{ record[column.name] || "Not recorded" }}</span>
</template>

<script setup lang="ts">
import { computed } from "vue";
const props = defineProps<{ record: Record<string, any>; column: { name: string } }>();
// A UTXO transaction has no single sender or recipient, so none is invented.
const bitcoin = computed(
  () => props.record._chain_code === "bitcoin" || /^Bitcoin\b/i.test(String(props.record.blockchain_id?.label ?? "")),
);
</script>
