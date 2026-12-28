<template>
  <!-- The S dialog every case door shares: the case, a reason for the audit log, what the door alone needs, then its result. -->
  <Teleport to="body">
    <dialog
      ref="dialog"
      class="case-dialog"
      :aria-labelledby="`${uid}-title`"
      @cancel="sending && $event.preventDefault()"
      @close="closed"
    >
      <template v-if="open">
        <div class="case-dialog-head">
          <h2 :id="`${uid}-title`" class="case-dialog-title">{{ title }}</h2>
          <button
            type="button"
            class="s-icon-btn case-dialog-x"
            aria-label="Close"
            :disabled="sending"
            @click="dismiss"
          >
            <Icon name="cross" :size="20" />
          </button>
        </div>
        <form v-if="!result" class="case-dialog-body" novalidate @submit.prevent="submit">
          <dl v-if="facts.length" class="case-dialog-facts">
            <div v-for="fact in facts" :key="fact.k">
              <dt>{{ fact.k }}</dt>
              <dd>
                <a
                  v-if="fact.href"
                  :href="fact.href"
                  target="_blank"
                  rel="noopener noreferrer"
                  class="s-link s-link-text"
                  >{{ fact.v }}<span class="sr-only"> (opens in a new tab)</span></a
                ><template v-else>{{ fact.v }}</template>
              </dd>
            </div>
          </dl>
          <slot name="choice" />
          <p v-if="note" class="m-0 s-muted">{{ note }}</p>
          <div>
            <label :for="`${uid}-reason`" class="case-dialog-label">Reason</label>
            <input
              :id="`${uid}-reason`"
              v-model="reason"
              class="s-field"
              type="text"
              placeholder="For the audit log"
              autocomplete="off"
              autofocus
              :aria-invalid="reasonError !== ''"
              :aria-describedby="reasonError ? `${uid}-reason-error` : undefined"
            />
            <p v-if="reasonError" :id="`${uid}-reason-error`" class="case-dialog-hint s-bad">{{ reasonError }}</p>
          </div>
          <slot />
          <p v-if="failure" role="alert" class="m-0 s-bad break-words"><DocsText :text="failure" /></p>
          <div class="case-dialog-actions">
            <button type="button" class="s-btn" :disabled="sending" @click="dismiss">Cancel</button>
            <button
              type="submit"
              class="s-btn"
              :class="ok ? 's-btn-primary' : 'case-dialog-wait'"
              :disabled="!ok || sending"
              :aria-busy="sending"
            >
              {{ confirm }}
            </button>
          </div>
        </form>
        <div v-else class="case-dialog-body">
          <p role="status" class="case-dialog-done">
            <Icon name="check" :size="20" style="color: #5dd6a0" />
            <span>{{ result }}</span>
          </p>
          <div class="case-dialog-actions">
            <button ref="closer" type="button" class="s-btn" @click="dismiss">Close</button>
          </div>
        </div>
      </template>
    </dialog>
  </Teleport>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, ref, useId, watch } from "vue";
import adminforth from "@/adminforth";
import Icon from "./Icon.vue";
import DocsText from "./DocsText.vue";
import { checkCountReason } from "../shared/treasuryCount";

const props = withDefaults(
  defineProps<{
    title: string;
    facts?: { k: string; v: string; href?: string }[];
    note?: string;
    confirm: string;
    done: string;
    /** What the door alone needs beyond the reason (an attestation, a typed amount). */
    ready?: boolean;
    /** Answers null when the door did it, else the sentence to show; it never throws. */
    send: (reason: string) => Promise<string | null>;
  }>(),
  { facts: () => [], note: "", ready: true },
);
const open = defineModel<boolean>("open", { required: true });
const emit = defineEmits<{ (e: "done"): void }>();

const uid = useId();
const dialog = ref<HTMLDialogElement | null>(null);
const closer = ref<HTMLButtonElement | null>(null);
const reason = ref("");
const sending = ref(false);
const failure = ref("");
const result = ref("");

// The backend's reason rule; a refusal still comes back from the door if the two ever differ.
const checked = computed(() => checkCountReason(reason.value));
const reasonError = computed(() => (reason.value.trim() === "" || checked.value.ok ? "" : checked.value.error));
const ok = computed(() => checked.value.ok && props.ready);

// Native and modal: the page behind is inert, Esc closes it, and focus returns to the button that opened it.
async function show(value: boolean) {
  if (value) {
    reason.value = "";
    failure.value = "";
    result.value = "";
    await nextTick();
    if (dialog.value && !dialog.value.open) dialog.value.showModal();
  } else if (dialog.value?.open) {
    dialog.value.close();
  }
}
watch(open, show);
onMounted(() => {
  if (open.value) void show(true);
});

function dismiss() {
  if (!sending.value) dialog.value?.close();
}

// A close event comes after the close: the dialog is not done while it sends (withStepUp closes it for the code's), or
// once submit opened it again.
function closed() {
  if (!sending.value && !dialog.value?.open) open.value = false;
}

async function submit() {
  if (!ok.value || sending.value || !checked.value.ok) return;
  sending.value = true;
  failure.value = "";
  const refusal = await props.send(checked.value.value);
  sending.value = false;
  if (dialog.value && !dialog.value.open) dialog.value.showModal();
  if (refusal !== null) {
    failure.value = refusal;
    return;
  }
  result.value = props.done;
  // The sidebar's counts follow a person's own decision at once, not at the next signal.
  void adminforth.menu.refreshMenuBadges();
  emit("done");
  // The form that held focus is gone: focus goes where the next step is.
  await nextTick();
  closer.value?.focus();
}
</script>

<style scoped>
.case-dialog {
  width: min(480px, calc(100vw - 32px));
  max-height: calc(100dvh - 112px);
  overflow-y: auto;
  box-sizing: border-box;
  margin: 88px auto auto;
  padding: 0;
  border: 1px solid #2c3742;
  border-radius: 10px;
  background: #151c23;
  color: #e9eef4;
  font-size: 14px;
  line-height: 20px;
  overscroll-behavior: contain;
}
.case-dialog::backdrop {
  background: rgb(11 16 21 / 72%);
  overflow: hidden;
  overscroll-behavior: contain;
}
.case-dialog-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 12px 12px 4px 24px;
}
.case-dialog-title {
  margin: 0;
  font-size: 20px;
  line-height: 28px;
  font-weight: 600;
}
/* A long title never narrows the 44 px target. */
.case-dialog-x {
  flex: none;
}
.case-dialog-x:hover {
  color: #e9eef4;
}
.case-dialog-body {
  display: flex;
  flex-direction: column;
  gap: 16px;
  padding: 8px 24px 24px;
}
.case-dialog-facts {
  margin: 0;
  display: flex;
  flex-wrap: wrap;
  gap: 12px 24px;
  padding: 12px 0;
  border-top: 1px solid #212b35;
  border-bottom: 1px solid #212b35;
}
.case-dialog-facts > div {
  flex: 0 1 auto;
  min-width: 0;
}
.case-dialog-facts dt {
  color: #9aa7b4;
}
.case-dialog-facts dd {
  margin: 0;
  font-weight: 600;
  font-variant-numeric: tabular-nums;
  overflow-wrap: anywhere;
}
.case-dialog-label {
  display: block;
  margin: 0 0 4px;
  color: #9aa7b4;
}
.case-dialog-hint {
  margin: 4px 0 0;
}
.case-dialog-actions {
  display: flex;
  flex-wrap: wrap;
  justify-content: flex-end;
  gap: 8px;
}
/* A button that waits for its fields reads as muted, not as an action. */
.case-dialog-wait[class] {
  color: #9aa7b4;
  opacity: 1;
}
.case-dialog-done {
  display: flex;
  align-items: center;
  gap: 8px;
  margin: 0;
  font-weight: 600;
}
/* An attestation: one 44px line, a 20px box that fills when ticked. */
.case-dialog :deep(.case-dialog-check) {
  display: flex;
  align-items: center;
  gap: 10px;
  width: 100%;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: #e9eef4;
  font: inherit;
  text-align: left;
  cursor: pointer;
}
.case-dialog :deep(.case-dialog-box) {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  width: 20px;
  height: 20px;
  box-sizing: border-box;
  border: 1px solid #6b7785;
  border-radius: 4px;
  color: #0b1015;
}
.case-dialog :deep(.case-dialog-check[aria-checked="true"] .case-dialog-box) {
  border-color: #e9eef4;
  background: #e9eef4;
}
@media (max-width: 819px) {
  .case-dialog {
    margin-top: 56px;
    max-height: calc(100dvh - 72px);
  }
  .case-dialog-head {
    padding-left: 16px;
  }
  .case-dialog-body {
    padding: 8px 16px 16px;
  }
}
</style>
