<template>
  <span class="group relative inline-flex align-middle">
    <button
      type="button"
      class="peer ml-1 inline-flex h-4 w-4 items-center justify-center rounded-full text-[11px] leading-none text-consoleTextFaint hover:text-consoleText focus-visible:text-consoleText"
      :aria-describedby="id"
    >
      <span aria-hidden="true">ⓘ</span><span class="sr-only">More information</span>
    </button>
    <span
      :id="id"
      role="tooltip"
      class="invisible absolute left-1/2 top-full z-30 mt-1.5 w-max max-w-[260px] -translate-x-1/2 whitespace-normal rounded border border-consoleLineStrong bg-consoleRaised px-2 py-1.5 text-left text-xs font-normal normal-case tracking-normal text-consoleText shadow-lg group-hover:visible peer-focus-visible:visible"
    >{{ text }}</span>
  </span>
</template>

<script setup lang="ts">
import { useId } from "vue";

defineProps<{ text: string }>();
const id = useId();
</script>
