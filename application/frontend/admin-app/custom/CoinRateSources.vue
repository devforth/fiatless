<template>
  <div class="space-y-4 text-sm leading-6 text-consoleText">
    <dl v-if="sources.length" class="grid gap-x-6 gap-y-2 sm:grid-cols-[9rem_minmax(0,1fr)]">
      <template v-for="[provider, instrument] in sources" :key="provider">
        <dt class="text-consoleTextDim">{{ providerName(provider) }}</dt>
        <dd class="console-figure break-all">{{ instrument }}</dd>
      </template>
    </dl>
    <p v-else class="text-consoleTextDim">No market rate sources are configured.</p>
    <details v-if="record.meta" class="text-[13px]">
      <summary class="w-fit cursor-pointer text-consoleTextDim">Stored metadata</summary>
      <pre class="mt-2 whitespace-pre-wrap break-all rounded border border-consoleLine bg-consolePage p-3">{{ JSON.stringify(record.meta, null, 2) }}</pre>
    </details>
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { RATE_PROVIDERS } from "./rateSources";

const props = defineProps<{ record: Record<string, unknown> }>();
const sources = computed(() => {
  const meta = props.record.meta;
  const mappings = meta && typeof meta === "object" && "rate_sources" in meta ? meta.rate_sources : null;
  return mappings && typeof mappings === "object" && !Array.isArray(mappings)
    ? Object.entries(mappings).filter((entry): entry is [string, string] => typeof entry[1] === "string").sort(([a], [b]) => a.localeCompare(b))
    : [];
});
const providerName = (name: string) => RATE_PROVIDERS.find(provider => provider.name === name)?.label.split(" — ")[0] ?? name;
</script>
