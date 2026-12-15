<template>
  <component :is="chat" v-if="allowed" :meta="meta" :adminUser="adminUser" />
</template>

<script setup lang="ts">
import { computed, defineAsyncComponent } from "vue";
import { useI18n } from "vue-i18n";
import { useCoreStore } from "@/stores/core";
import { CHAT_MARKUP, CHAT_WORDING, closedByDefault, mayAsk, noteDroppedChart } from "../lib/assistantGate";

const props = defineProps<{ meta: Record<string, unknown>; adminUser: unknown }>();

// Loaded on first render, so a role without the key never fetches the chat; nothing renders before the profile is set.
const chat = defineAsyncComponent(async () => {
  const [{ default: purify }, surface] = await Promise.all([
    import("dompurify"),
    import("@@/plugins/AdminForthAgentPlugin/ChatSurface.vue"),
  ]);
  purify.setConfig(CHAT_MARKUP);
  purify.addHook("afterSanitizeAttributes", noteDroppedChart);
  return surface;
});
const allowed = computed(() => mayAsk(props.adminUser));

const { locale, mergeLocaleMessage } = useI18n({ useScope: "global" });
mergeLocaleMessage(locale.value, CHAT_WORDING);

try {
  closedByDefault(window.localStorage, useCoreStore().config?.brandName);
} catch {
  // Blocked storage: the panel may open once, which is harmless.
}
</script>
