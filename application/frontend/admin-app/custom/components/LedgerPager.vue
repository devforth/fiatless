<template>
  <!-- The list's foot: "1–10 of 30" and the two page buttons. -->
  <div class="ledger-foot">
    <p role="status" class="s-muted s-num m-0">{{ range }}</p>
    <div class="flex gap-2">
      <button type="button" class="ledger-pager" aria-label="Previous page" :disabled="first" @click="emit('go', -1)">
        <svg
          width="16"
          height="16"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          stroke-width="2"
          stroke-linecap="round"
          stroke-linejoin="round"
          aria-hidden="true"
        >
          <path d="M14.5 6l-6 6 6 6" />
        </svg>
      </button>
      <button type="button" class="ledger-pager" aria-label="Next page" :disabled="last" @click="emit('go', 1)">
        <svg
          width="16"
          height="16"
          viewBox="0 0 24 24"
          fill="none"
          stroke="currentColor"
          stroke-width="2"
          stroke-linecap="round"
          stroke-linejoin="round"
          aria-hidden="true"
        >
          <path d="M9.5 6l6 6-6 6" />
        </svg>
      </button>
    </div>
  </div>
</template>

<script setup lang="ts">
defineProps<{ range: string; first: boolean; last: boolean }>();
const emit = defineEmits<{ (e: "go", step: number): void }>();
</script>
