<template><span hidden /></template>

<script setup lang="ts">
import { onBeforeUnmount, onMounted } from "vue";
import websocket from "@/websocket";
import { useCoreStore } from "@/stores/core";
import { canAny } from "../shared/can";
import { TOPIC_KEYS, liveTopicPath, type LiveTopic } from "../shared/liveTopics";

// Renderless: emits "change" when any of its topics moves. Pages refetch through their own gated routes.
const props = defineProps<{ topics: readonly LiveTopic[] }>();
const emit = defineEmits<{ change: [] }>();

const core = useCoreStore();
const offs: (() => void)[] = [];
let timer: ReturnType<typeof setTimeout> | null = null;

// Topics that fire together cost one refetch.
function changed(): void {
  if (timer) return;
  timer = setTimeout(() => {
    timer = null;
    emit("change");
  }, 250);
}

// A dropped socket or a hidden tab can miss a signal: refetch when the page is back.
function visible(): void {
  if (document.visibilityState === "visible") changed();
}

onMounted(() => {
  for (const topic of props.topics) {
    // Subscribing without a key is refused by the server anyway; skipping it keeps the socket quiet.
    if (canAny(core.adminUser, TOPIC_KEYS[topic])) offs.push(websocket.subscribe(liveTopicPath(topic), changed));
  }
  document.addEventListener("visibilitychange", visible);
  window.addEventListener("online", changed);
});

onBeforeUnmount(() => {
  for (const off of offs) off();
  document.removeEventListener("visibilitychange", visible);
  window.removeEventListener("online", changed);
  if (timer) clearTimeout(timer);
});
</script>
