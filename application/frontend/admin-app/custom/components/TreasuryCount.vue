<template>
  <!-- One per page, outside the lines that open it: a refresh that ends a line keeps an open dialog and its refusal. -->
  <Teleport to="body">
    <dialog
      ref="dialog"
      class="count-dialog border border-consoleLineStrong bg-consoleSurface text-consoleText"
      :aria-labelledby="`${uid}-title`"
      @cancel="sending && $event.preventDefault()"
      @close="shown = null"
    >
      <template v-if="shown">
        <header class="flex items-center justify-between gap-4 px-6 pb-1 pt-3">
          <h2 :id="`${uid}-title`" class="m-0 text-xl font-semibold">
            {{ starting ? `Start counting ${shown.symbol}` : "Count treasury money" }}
          </h2>
          <button
            class="count-close s-icon-btn"
            type="button"
            aria-label="Close"
            :disabled="sending"
            @click="closeDialog"
          >
            <svg
              viewBox="0 0 16 16"
              width="16"
              height="16"
              fill="none"
              stroke="currentColor"
              stroke-width="1.5"
              aria-hidden="true"
            >
              <path d="m4 4 8 8M12 4l-8 8" />
            </svg>
          </button>
        </header>

        <form class="count-body" @submit.prevent="submit">
          <p v-if="starting" class="m-0">
            From now on, {{ shown.symbol }} top-ups and outside spends count by themselves.
          </p>
          <template v-else>
            <p class="m-0 break-all text-xl font-semibold tabular-nums">
              {{ shown.gap }} <span class="font-normal text-consoleTextDim">{{ shown.symbol }}</span>
            </p>
            <p class="m-0 mt-1 text-consoleTextDim">On chain, not counted yet. Counting lets payouts use it.</p>
          </template>
          <dl class="count-facts">
            <div>
              <dt>On chain at the treasury</dt>
              <dd class="tabular-nums">{{ shown.custody?.treasury }} {{ shown.symbol }}</dd>
            </div>
            <div>
              <dt>Counted by the ledger</dt>
              <dd class="tabular-nums">{{ shown.counted }} {{ shown.symbol }}</dd>
            </div>
            <div>
              <dt>Read at</dt>
              <dd>
                Block {{ chainPosition(shown.custody?.position) }} · {{ formatConsoleDateTime(shown.custody?.read_at) }}
              </dd>
            </div>
          </dl>

          <label :for="`${uid}-reason`">Reason</label>
          <input
            :id="`${uid}-reason`"
            v-model="reason"
            type="text"
            required
            autofocus
            autocomplete="off"
            :placeholder="
              starting ? 'Audit only, e.g. the ledger matches the chain' : 'Audit only, e.g. the faucet top-up'
            "
            :aria-invalid="reasonError !== ''"
            :aria-describedby="`${uid}-reason-help`"
          />
          <p
            :id="`${uid}-reason-help`"
            class="count-help"
            :class="reasonError ? 'text-consoleNegative' : 'text-consoleTextDim'"
          >
            {{ reasonError || "Kept in the audit log with your name." }}
          </p>

          <template v-if="!starting">
            <label :for="`${uid}-typed`">Type {{ shown.gap }} to confirm</label>
            <input
              :id="`${uid}-typed`"
              v-model="typed"
              type="text"
              inputmode="decimal"
              autocomplete="off"
              spellcheck="false"
              class="tabular-nums"
              :aria-invalid="typedWrong"
              :aria-describedby="`${uid}-typed-help`"
            />
            <p
              :id="`${uid}-typed-help`"
              class="count-help"
              :class="typedWrong ? 'text-consoleNegative' : 'text-consoleTextDim'"
            >
              {{ typedWrong ? "This is not the amount shown." : "Type the amount back to confirm it." }}
            </p>
          </template>

          <p v-if="failure" role="alert" class="m-0 mt-4 text-consoleNegative">{{ failure }}</p>
        </form>

        <footer class="count-footer">
          <button type="button" class="s-btn" :disabled="sending" @click="closeDialog">Cancel</button>
          <button type="button" class="s-btn s-btn-primary" :disabled="!check.ok || sending" @click="submit">
            {{ starting ? (sending ? "Starting…" : "Start counting") : sending ? "Counting…" : "Count" }}
          </button>
        </footer>
      </template>
    </dialog>
  </Teleport>
</template>

<script setup lang="ts">
import { computed, nextTick, ref, useId } from "vue";
import adminforth from "@/adminforth";
import { chainPosition } from "../lib/chainStatus";
import { formatConsoleDateTime } from "../shared/consoleDate";
import {
  checkCountReason,
  countBody,
  countedMessage,
  countRefusal,
  parseCountSubmission,
  typedBack,
  type TreasuryAsset,
} from "../shared/treasuryCount";
import { consoleReply } from "../shared/api";

// The page opens it with an asset its countOffer offered; the dialog keeps what it was opened with.
const props = defineProps<{ networkId: string }>();
// counted: the Count landed; changed: it was refused, and the figures behind it may have moved.
const emit = defineEmits<{ (e: "counted"): void; (e: "changed"): void }>();

const uid = useId();
const dialog = ref<HTMLDialogElement | null>(null);
// What the operator reviews is what is sent: a live refresh does not change an open dialog.
const shown = ref<TreasuryAsset | null>(null);
const reason = ref("");
const typed = ref("");
const sending = ref(false);
const failure = ref("");
const starting = computed(() => shown.value?.gap_state === "none");

const check = computed(() =>
  shown.value
    ? parseCountSubmission(countBody(props.networkId, shown.value, reason.value, typed.value))
    : { ok: false as const, error: "" },
);
const reasonError = computed(() => {
  if (reason.value.trim() === "") return "";
  const result = checkCountReason(reason.value);
  return result.ok ? "" : result.error;
});
const typedWrong = computed(() => typed.value.trim() !== "" && !typedBack(typed.value, shown.value?.gap ?? ""));

// Rendered before showModal, so focus lands on the reason.
async function open(asset: TreasuryAsset) {
  shown.value = JSON.parse(JSON.stringify(asset)) as TreasuryAsset;
  reason.value = "";
  typed.value = "";
  failure.value = "";
  await nextTick();
  dialog.value?.showModal();
}
defineExpose({ open });

function closeDialog() {
  if (!sending.value) dialog.value?.close();
}

async function submit() {
  if (!shown.value || !check.value.ok || sending.value) return;
  sending.value = true;
  failure.value = "";
  try {
    const reply = await consoleReply(
      "POST",
      "/treasury/counts",
      countBody(props.networkId, shown.value, reason.value, typed.value),
    );
    if (reply.ok) {
      const message = countedMessage(reply.body, shown.value.symbol, starting.value);
      sending.value = false;
      // Said by a toast once the page is live again; the refresh that follows ends the line that offered it.
      dialog.value?.close();
      adminforth.alert({ variant: "success", message });
      void adminforth.menu.refreshMenuBadges();
      emit("counted");
      return;
    }
    failure.value = countRefusal(reply.status, reply.body);
  } catch {
    failure.value =
      "The request did not complete. Reload the page to see whether it was counted; a second Count of the same reading is refused.";
  }
  sending.value = false;
  emit("changed");
}
</script>

<style scoped>
/* The S dialog: radius 10 on the card colour, 14px text, 44px fields and buttons, the main action last. */
.count-dialog {
  width: min(560px, calc(100vw - 32px));
  max-height: calc(100dvh - 32px);
  margin: auto;
  padding: 0;
  border-radius: 10px;
  font-size: 14px;
  line-height: 20px;
}
.count-dialog[open] {
  display: flex;
  flex-direction: column;
}
.count-dialog::backdrop {
  background: rgb(11 16 21 / 72%);
}
.count-body {
  min-height: 0;
  overflow-y: auto;
  padding: 8px 24px 16px;
}
.count-body label {
  display: block;
  margin-top: 16px;
  margin-bottom: 4px;
  @apply text-consoleTextDim;
}
.count-body input {
  @apply border-consoleFieldEdge bg-consolePage text-consoleText;
  width: 100%;
  min-height: 44px;
  border-width: 1px;
  border-radius: 8px;
  padding: 0 12px;
  font-size: 14px;
}
.count-body [aria-invalid="true"] {
  @apply border-consoleNegative;
}
.count-help {
  min-height: 20px;
  margin-top: 4px;
}
.count-facts {
  margin-top: 16px;
  display: grid;
  grid-template-columns: max-content 1fr;
  gap: 6px 16px;
}
.count-facts > div {
  display: contents;
}
.count-facts dt {
  @apply text-consoleTextDim;
}
.count-facts dd {
  overflow-wrap: anywhere;
}
.count-footer {
  display: flex;
  flex-wrap: wrap;
  justify-content: flex-end;
  gap: 8px;
  flex-shrink: 0;
  padding: 0 24px 24px;
}
.count-close:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}
@media (max-width: 480px) {
  .count-dialog {
    width: calc(100vw - 16px);
    max-height: calc(100dvh - 16px);
  }
  .count-body {
    padding: 8px 16px 16px;
  }
  .count-footer {
    padding: 0 16px 16px;
  }
}
</style>
