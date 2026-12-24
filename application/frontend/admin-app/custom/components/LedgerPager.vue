<template>
  <!-- The list's foot: "1–10 of 30" and the two page buttons. -->
  <div class="ledger-foot">
    <p role="status" class="s-muted s-num m-0">{{ range }}</p>
    <div class="flex gap-2">
      <button type="button" class="ledger-pager" aria-label="Previous page" :disabled="first" @click="emit('go', -1)">
        <Icon name="back" />
      </button>
      <button type="button" class="ledger-pager" aria-label="Next page" :disabled="last" @click="emit('go', 1)">
        <Icon name="chevron" />
      </button>
    </div>
  </div>
</template>

<script setup lang="ts">
import Icon from "./Icon.vue";

defineProps<{ range: string; first: boolean; last: boolean }>();
const emit = defineEmits<{ (e: "go", step: number): void }>();
</script>
