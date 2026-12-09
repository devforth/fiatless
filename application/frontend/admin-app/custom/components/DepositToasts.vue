<template>
  <!-- Renderless: a treasury top-up's change of stage becomes one toast in this tab. -->
  <LiveUpdates :topics="['balances', 'transactions']" @change="changed" />
</template>

<script setup lang="ts">
import { onBeforeUnmount, onMounted } from "vue";
import adminforth from "@/adminforth";
import LiveUpdates from "./LiveUpdates.vue";
import { baseline, dialogOpen, nextToasts, type Arrival, type Seen, type Toast } from "../lib/depositToasts";
import { badgeRefreshDelay } from "../lib/topBar";
import { consoleReply } from "../shared/api";

let seen: Seen | null = null;
let queue: Toast[] = [];
let waiting: ReturnType<typeof setTimeout> | null = null;
let reading = false;
let again = false;
let last = 0;
let timer: ReturnType<typeof setTimeout> | null = null;

// Every tab of every page reads this, at a second and a half each at airdrop scale: at most one read per 10 s.
function changed() {
  if (timer) return;
  timer = setTimeout(
    () => {
      timer = null;
      last = Date.now();
      void read();
    },
    badgeRefreshDelay(last, Date.now(), 10_000),
  );
}

// A toast over an open dialog would cover its buttons: it waits for the dialog to close.
function flush() {
  waiting = null;
  if (dialogOpen(document)) {
    waiting = setTimeout(flush, 1000);
    return;
  }
  for (const toast of queue) adminforth.alert({ variant: toast.variant, message: toast.message });
  queue = [];
}

// A signal during a read may have missed it: read once more after.
async function read() {
  if (reading) {
    again = true;
    return;
  }
  reading = true;
  try {
    const reply = await consoleReply("GET", "/receive/arrivals");
    if (!reply.ok) return;
    const listed = (reply.body as { arrivals?: unknown } | null)?.arrivals;
    const arrivals: Arrival[] = Array.isArray(listed) ? listed : [];
    if (seen === null) {
      seen = baseline(arrivals);
      return;
    }
    const step = nextToasts(seen, arrivals);
    seen = step.seen;
    queue.push(...step.toasts);
    if (queue.length && !waiting) flush();
  } catch {
    // The next signal reads again; a missed stage is said then, once.
  } finally {
    reading = false;
    if (again) {
      again = false;
      void read();
    }
  }
}

onMounted(() => {
  last = Date.now();
  void read();
});
onBeforeUnmount(() => {
  if (waiting) clearTimeout(waiting);
  if (timer) clearTimeout(timer);
});
</script>
