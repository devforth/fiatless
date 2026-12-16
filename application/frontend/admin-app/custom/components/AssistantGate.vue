<template>
  <component :is="chat" v-if="allowed" :meta="meta" :adminUser="adminUser" />
</template>

<script setup lang="ts">
import { computed, defineAsyncComponent } from "vue";
import { useI18n } from "vue-i18n";
import { useCoreStore } from "@/stores/core";
import { CHAT_WORDING, closedByDefault, mayAsk } from "../lib/assistantGate";

const props = defineProps<{ meta: Record<string, unknown>; adminUser: unknown }>();

// Loaded on first render, so a role without the key never fetches the chat.
const chat = defineAsyncComponent(() => import("@@/plugins/AdminForthAgentPlugin/ChatSurface.vue"));
const allowed = computed(() => mayAsk(props.adminUser));

const { locale, mergeLocaleMessage } = useI18n({ useScope: "global" });
mergeLocaleMessage(locale.value, CHAT_WORDING);

try {
  closedByDefault(window.localStorage, useCoreStore().config?.brandName);
} catch {
  // Blocked storage: the panel may open once, which is harmless.
}
</script>
