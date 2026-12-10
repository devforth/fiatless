<template>
  <!-- AdminForth's LoginView in the S sign-in: this injection is the card's head; the frame and Forgot password? join it. -->
  <div class="fiatless-login" :data-mode="mode">
    <SignInChrome :mode="mode" :target="modal" />
    <SignInHead title="Sign in" :step="1" />
    <p v-if="ended" role="status" class="fiatless-ended">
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
        class="flex-none"
      >
        <path d="M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM12 7.5V12l3 2" />
      </svg>
      <span>{{ ended }}</span>
    </p>
    <Teleport v-if="form" :to="form">
      <div class="fiatless-forgot">
        <button
          type="button"
          class="fiatless-text"
          :aria-expanded="help ? 'true' : 'false'"
          aria-controls="fiatless-forgot-help"
          @click="help = !help"
        >
          Forgot password?
        </button>
        <span id="fiatless-forgot-help" class="fiatless-muted" :hidden="!help">Ask an admin</span>
      </div>
    </Teleport>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watchEffect } from "vue";
import { useI18n } from "vue-i18n";
import { useCoreStore } from "@/stores/core";
import { resolveDeploymentMode } from "../shared/deploymentMode";
import { SESSION_EVIDENCE_KEY, expiredSession } from "../lib/sessionEvidence";
import { sessionEndedLine, signInMessages } from "../lib/signIn";
import SignInChrome from "./SignInChrome.vue";
import SignInHead from "./SignInHead.vue";

const props = defineProps<{ meta?: { mode?: string } }>();
const core = useCoreStore();
const { locale, mergeLocaleMessage } = useI18n({ useScope: "global" });
const mode = computed(() => resolveDeploymentMode(props.meta));
const help = ref(false);
const ended = (() => {
  try {
    return sessionEndedLine(expiredSession(sessionStorage.getItem(SESSION_EVIDENCE_KEY)));
  } catch {
    return "";
  }
})();

// Native auth, password-manager fields and the return route stay; only words and presentation change.
watchEffect(() => mergeLocaleMessage(locale.value, signInMessages(core.config?.rememberMeDuration)));

// The column around the card and the form inside it: the frame and Forgot password? render there.
const modal = ref<HTMLElement | null>(null);
const form = ref<HTMLFormElement | null>(null);
let observer: MutationObserver | undefined;
onMounted(async () => {
  await nextTick();
  const root = document.querySelector<HTMLElement>("#authentication-modal");
  if (!root) return;
  modal.value = root;
  form.value = root.querySelector("form");
  let initializedRemember = false;
  let previousError: Element | null = null;
  let wasBusy = false;
  const enhanceNativeForm = () => {
    const email = root.querySelector<HTMLInputElement>("input#username");
    const password = root.querySelector<HTMLInputElement>("input#password");
    const emailLabel = root.querySelector("label[for=username]");
    const remember = root.querySelector<HTMLInputElement>('input[type="checkbox"]');
    const submit = root.querySelector<HTMLButtonElement>('button[type="submit"]');
    const error = root.querySelector<HTMLElement>(".afcl-dialog-panel-error");
    const busy = !!submit?.querySelector("svg");
    // AdminForth's Input puts the id on its wrapper too; drop it so each label points at the real control.
    for (const input of [email, password]) {
      if (input && input.parentElement?.id === input.id) input.parentElement.removeAttribute("id");
      // The S fields carry no sample text.
      if (input?.placeholder) input.placeholder = "";
    }
    if (emailLabel && emailLabel.textContent !== "Email") emailLabel.textContent = "Email";
    if (email && email.type !== "email") email.type = "email";
    if (submit) {
      submit.disabled = busy;
      submit.setAttribute("aria-busy", String(busy));
    }
    if (remember && !initializedRemember) {
      initializedRemember = true;
      if (!remember.checked) remember.click();
    }
    if (error) {
      error.id = "fiatless-login-error";
      email?.setAttribute("aria-invalid", "true");
      password?.setAttribute("aria-invalid", "true");
      email?.setAttribute("aria-describedby", error.id);
      password?.setAttribute("aria-describedby", error.id);
      // AdminForth keeps the password after a failure; clear it through an input event so Vue's model follows.
      if (password && (error !== previousError || (wasBusy && !busy))) {
        password.value = "";
        password.dispatchEvent(new Event("input", { bubbles: true }));
        password.focus();
      }
    }
    previousError = error;
    wasBusy = busy;
  };
  enhanceNativeForm();
  observer = new MutationObserver(enhanceNativeForm);
  observer.observe(root, { childList: true, subtree: true, attributes: true, attributeFilter: ["type"] });
});
onUnmounted(() => observer?.disconnect());
</script>

<style>
/* The sign-in page, here because this injection loads with the SPA and so reaches the plugin's pages; every rule
   names the sign-in column. */
html.dark
  div:has(> #authentication-modal:is(:has(.fiatless-login), .af-two-factors-confirmation, .af-two-factors-setup)) {
  height: auto;
  min-height: 100dvh;
}
html.dark
  :is(
    #authentication-modal:has(.fiatless-login),
    #authentication-modal.af-two-factors-confirmation,
    #authentication-modal.af-two-factors-setup
  ) {
  display: flex;
  flex-direction: column;
  align-items: center;
  justify-content: center;
  gap: 24px;
  box-sizing: border-box;
  width: 100%;
  min-width: 0;
  height: auto;
  min-height: 100dvh;
  max-height: none;
  padding: calc(var(--console-plate, 0px) + 48px) 24px 72px;
  border: 0;
  border-radius: 0;
  background: #0e1318;
  color: #e9eef4;
  font-size: 14px;
  line-height: 20px;
}
html.dark #authentication-modal:has(.fiatless-login) > div {
  width: 100%;
  max-width: 400px;
  padding: 0;
}
html.dark #authentication-modal .fiatless-brand {
  order: -1;
  display: flex;
  align-items: center;
  gap: 10px;
  margin: 0;
  font-size: 20px;
  line-height: 28px;
  font-weight: 600;
}
html.dark #authentication-modal .fiatless-host {
  order: 1;
  margin: 0;
  color: #9aa7b4;
  overflow-wrap: anywhere;
}

/* The card: no edge, radius 10, 24 inside; its head is the step's name and dots. */
html.dark
  :is(
    #authentication-modal:has(.fiatless-login),
    #authentication-modal.af-two-factors-confirmation,
    #authentication-modal.af-two-factors-setup
  )
  .af-login-popup[class] {
  width: 100%;
  max-width: 400px;
  box-sizing: border-box;
  padding: 24px;
  overflow: visible;
  border: 0;
  border-radius: 10px;
  background: #151c23;
  box-shadow: none;
}
html.dark
  :is(
    #authentication-modal:has(.fiatless-login),
    #authentication-modal.af-two-factors-confirmation,
    #authentication-modal.af-two-factors-setup
  )
  .afcl-dialog-panel-header[class] {
  display: flex;
  align-items: center;
  gap: 16px;
  margin: 0 0 24px;
  padding: 0;
  border: 0;
}
html.dark #authentication-modal .afcl-dialog-panel-header:has(.fiatless-ended) {
  margin-bottom: 16px;
}
html.dark #authentication-modal:has(.fiatless-login) .afcl-dialog-panel-title-wrap {
  flex: 1 1 auto;
  min-width: 0;
}
html.dark #authentication-modal .af-2fa-header > :is(.afcl-dialog-panel-icon, .afcl-dialog-panel-title-wrap) {
  display: none;
}
html.dark #authentication-modal .fiatless-step-head {
  flex: 1 1 auto;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  min-width: 0;
}
html.dark #authentication-modal .fiatless-step-title {
  margin: 0;
  font-size: 20px;
  line-height: 28px;
  font-weight: 600;
  color: #e9eef4;
}
html.dark #authentication-modal .fiatless-dots {
  display: flex;
  align-items: center;
  min-height: 20px;
  margin: 0;
  padding: 0;
  list-style: none;
}
html.dark #authentication-modal .fiatless-dots > li {
  display: flex;
  align-items: center;
}
html.dark #authentication-modal .fiatless-dot-line {
  width: 24px;
  height: 2px;
  background: #2c3742;
}
html.dark #authentication-modal .fiatless-dot {
  flex: none;
  box-sizing: border-box;
  width: 10px;
  height: 10px;
  border: 2px solid #6b7785;
  border-radius: 50%;
}
html.dark #authentication-modal .fiatless-dot[data-state="done"] {
  border: 0;
  background: #5dd6a0;
}
html.dark #authentication-modal .fiatless-dot[data-state="now"] {
  width: 12px;
  height: 12px;
  margin: -1px;
  padding: 2px;
  border-color: #e9eef4;
  background: #e9eef4;
  background-clip: content-box;
}
html.dark #authentication-modal .fiatless-ended {
  display: flex;
  align-items: center;
  gap: 6px;
  margin: 24px 0 0;
  color: #9aa7b4;
}
html.dark #authentication-modal .fiatless-muted {
  color: #9aa7b4;
}

/* The form lays out with the body, so the refusal AdminForth draws after it sits above Continue. */
html.dark
  :is(
    #authentication-modal:has(.fiatless-login),
    #authentication-modal.af-two-factors-confirmation,
    #authentication-modal.af-two-factors-setup
  )
  .afcl-dialog-panel-body[class] {
  display: flex;
  flex-direction: column;
  gap: 16px;
  padding: 0;
}
html.dark #authentication-modal:has(.fiatless-login) form {
  display: contents;
}
html.dark #authentication-modal:has(.fiatless-login) form > * {
  margin: 0;
}
html.dark #authentication-modal:has(.fiatless-login) form > div:nth-child(1) {
  order: 1;
}
html.dark #authentication-modal:has(.fiatless-login) form > div:nth-child(2) {
  order: 2;
}
html.dark #authentication-modal:has(.fiatless-login) form > div:has(> .afcl-checkbox) {
  order: 3;
}
html.dark #authentication-modal:has(.fiatless-login) .afcl-dialog-panel-error {
  order: 4;
}
html.dark #authentication-modal:has(.fiatless-login) form > button[type="submit"] {
  order: 5;
}
html.dark #authentication-modal:has(.fiatless-login) form > .fiatless-forgot {
  order: 6;
}
html.dark #authentication-modal:has(.fiatless-login) form label[for] {
  display: block;
  margin: 0 0 4px;
  font-size: 14px;
  line-height: 20px;
  font-weight: 400;
  color: #9aa7b4;
}
html.dark #authentication-modal:has(.fiatless-login) input:not([type="checkbox"]) {
  width: 100%;
  height: 44px;
  box-sizing: border-box;
  padding: 0 12px;
  border: 1px solid #6b7785;
  border-radius: 8px;
  background: #0e1318;
  color: #e9eef4;
  font-size: 14px;
  box-shadow: none;
}
html.dark #authentication-modal:has(.fiatless-login) input#password {
  padding-right: 44px;
}
html.dark #authentication-modal:has(.fiatless-login) input[aria-invalid="true"] {
  border-color: #ff8a80;
}
html.dark #authentication-modal:has(.fiatless-login) .afcl-input-wrapper > div {
  padding: 0;
}
html.dark #authentication-modal .afcl-input-password-toggle[class] {
  width: 44px;
  height: 44px;
  min-height: 44px;
  padding: 0;
  border: 0;
  border-radius: 8px;
  background: transparent;
  color: #9aa7b4;
  box-shadow: none;
}
html.dark #authentication-modal .afcl-input-password-toggle:hover {
  color: #e9eef4;
}
/* Stay signed in: a 20px box inside a 44px target. */
html.dark #authentication-modal:has(.fiatless-login) .afcl-checkbox {
  height: auto;
  min-height: 44px;
}
html.dark #authentication-modal:has(.fiatless-login) .afcl-checkbox input[type="checkbox"] {
  width: 44px;
  height: 44px;
  min-width: 44px;
  min-height: 44px;
  margin: 0 -12px;
  box-sizing: border-box;
  border: 12px solid transparent;
  border-radius: 18px;
  background: transparent;
  background-clip: padding-box;
  box-shadow: inset 0 0 0 2px #6b7785;
}
html.dark #authentication-modal:has(.fiatless-login) .afcl-checkbox input[type="checkbox"]:checked {
  background-color: #e9eef4;
  box-shadow: none;
}
html.dark #authentication-modal:has(.fiatless-login) .afcl-checkbox input[type="checkbox"] + div {
  color: #0b1015;
}
html.dark #authentication-modal:has(.fiatless-login) .afcl-checkbox label[for] {
  display: inline;
  margin: 0 0 0 10px;
  color: #e9eef4;
  cursor: pointer;
}
html.dark
  :is(
    #authentication-modal:has(.fiatless-login),
    #authentication-modal.af-two-factors-confirmation,
    #authentication-modal.af-two-factors-setup
  )
  :is(.afcl-dialog-panel-error, .af-2fa-code-error)[class] {
  display: flex;
  align-items: center;
  gap: 6px;
  margin: 0;
  padding: 0;
  border: 0;
  background: transparent;
  color: #ff8a80;
  font-size: 14px;
  line-height: 20px;
}
html.dark #authentication-modal:has(.fiatless-login) form > button[type="submit"] {
  width: 100%;
  height: 44px;
  min-height: 44px;
  border: 1px solid #6ba6ff;
  border-radius: 8px;
  background: #6ba6ff;
  color: #0b1015;
  font-size: 14px;
  font-weight: 600;
  box-shadow: none;
}
html.dark #authentication-modal:has(.fiatless-login) form > button[type="submit"]:hover {
  border-color: #7fb3ff;
  background: #7fb3ff;
}
html.dark #authentication-modal .fiatless-forgot {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0 12px;
  min-height: 44px;
  margin: -4px 0 -12px;
}
html.dark #authentication-modal .fiatless-text {
  display: inline-flex;
  align-items: center;
  min-width: 44px;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: #6ba6ff;
  font: inherit;
  font-weight: 600;
  cursor: pointer;
}
html.dark #authentication-modal .fiatless-text:hover {
  text-decoration: underline;
}

/* The second step: one 56px code field, then Back as a link at the card's foot. */
html.dark #authentication-modal .af-2fa-code > div:first-child p {
  margin: 0 0 4px;
  font-size: 14px;
  line-height: 20px;
  font-weight: 400;
  color: #9aa7b4;
}
html.dark #authentication-modal .af-2fa-code > div:first-child p > span {
  display: none;
}
html.dark #authentication-modal .af-2fa-otp-root {
  display: block;
}
html.dark #authentication-modal .afcl-code-input[class] {
  display: flex;
  align-items: center;
  justify-content: flex-start;
  gap: 0;
  width: 100%;
  height: 56px;
  box-sizing: border-box;
  padding: 0 12px;
  border: 1px solid #6b7785;
  border-radius: 8px;
  background: #0e1318;
}
html.dark #authentication-modal .afcl-code-input:focus-within {
  border-color: #7fb3ff;
  outline: 2px solid #7fb3ff;
  outline-offset: 0;
}
html.dark #authentication-modal .afcl-code-input:has(input[aria-invalid="true"]) {
  border-color: #ff8a80;
}
html.dark #authentication-modal .afcl-code-input-cell[class] {
  width: auto;
  min-width: 0;
  height: auto;
  padding: 0 3px;
  border: 0;
  background: transparent;
  box-shadow: none;
  color: #e9eef4;
  font-size: 20px;
  line-height: 28px;
  font-weight: 600;
}
html.dark #authentication-modal .afcl-code-input-separator {
  display: none;
}
html.dark
  :is(#authentication-modal.af-two-factors-confirmation, #authentication-modal.af-two-factors-setup)
  .afcl-dialog-panel-footer[class] {
  justify-content: flex-start;
  margin: 12px 0 -12px;
  padding: 0;
  border: 0;
  background: transparent;
}
html.dark #authentication-modal .af-2fa-back-to-login[class] {
  min-width: 44px;
  min-height: 44px;
  height: auto;
  margin: 0;
  padding: 0;
  justify-content: flex-start;
  border: 0;
  background: transparent;
  color: #6ba6ff;
  font-size: 14px;
  font-weight: 600;
  box-shadow: none;
}
html.dark #authentication-modal .af-2fa-back-to-login:hover {
  text-decoration: underline;
}
html.dark #authentication-modal .af-2fa-buttons {
  margin-inline-start: 0;
}
/* The plugin repeats a refused code in a toast; the card already says it, once. */
html:has(#authentication-modal .af-2fa-code-error) .af-toast-stack {
  display: none;
}

/* A first sign-in: the QR code on the left, its time and the key on the right, the code field across. */
html.dark #authentication-modal.af-two-factors-setup .af-2fa-body[class] {
  display: grid;
  grid-template-columns: 148px minmax(0, 1fr);
  gap: 16px 24px;
  align-items: start;
}
html.dark #authentication-modal.af-two-factors-setup .af-2fa-body > div:first-child,
html.dark #authentication-modal.af-two-factors-setup .af-2fa-body > div:first-child > div {
  display: contents;
}
html.dark #authentication-modal.af-two-factors-setup .af-2fa-body > div:first-child > p {
  grid-column: 2;
  grid-row: 1;
  margin: 0;
  font-weight: 400;
  color: #e9eef4;
}
html.dark #authentication-modal.af-two-factors-setup .af-2fa-body > div:first-child > p > span {
  display: none;
}
html.dark #authentication-modal.af-two-factors-setup .af-2fa-body > div:first-child > div > div:first-child {
  grid-column: 1;
  grid-row: 1 / span 2;
  width: 148px;
  height: 148px;
  box-sizing: border-box;
  padding: 10px;
  border-radius: 8px;
  background: #e9eef4;
}
html.dark #authentication-modal.af-two-factors-setup .af-2fa-body > div:first-child > div > div:last-child {
  display: none;
}
html.dark #authentication-modal.af-two-factors-setup .af-2fa-body > div:nth-child(2) {
  grid-column: 2;
  grid-row: 2;
  min-width: 0;
}
html.dark #authentication-modal.af-two-factors-setup .af-2fa-body > div:nth-child(2) > p {
  margin: 0 0 4px;
  font-size: 14px;
  line-height: 20px;
  font-weight: 400;
  letter-spacing: 0;
  text-transform: none;
  color: #9aa7b4;
}
html.dark #authentication-modal.af-two-factors-setup .af-2fa-body > div:nth-child(2) > div {
  display: flex;
  align-items: center;
  gap: 4px;
  padding: 0;
  border: 0;
  background: transparent;
}
html.dark #authentication-modal .af-2fa-secret[class] {
  font-family: inherit;
  font-size: 14px;
  font-weight: 600;
  letter-spacing: 0;
  color: #e9eef4;
  font-variant-numeric: tabular-nums;
}
html.dark #authentication-modal .af-2fa-copy-btn[class] {
  width: 44px;
  height: 44px;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: #9aa7b4;
  box-shadow: none;
}
html.dark #authentication-modal .af-2fa-copy-btn:hover {
  color: #e9eef4;
}
html.dark #authentication-modal.af-two-factors-setup .af-2fa-body > :is(.af-2fa-code, .af-2fa-code-error) {
  grid-column: 1 / -1;
}

@media (max-width: 819px) {
  html.dark
    :is(
      #authentication-modal:has(.fiatless-login),
      #authentication-modal.af-two-factors-confirmation,
      #authentication-modal.af-two-factors-setup
    ) {
    padding: calc(var(--console-plate, 0px) + 32px) 16px 40px;
  }
  html.dark
    :is(
      #authentication-modal:has(.fiatless-login),
      #authentication-modal.af-two-factors-confirmation,
      #authentication-modal.af-two-factors-setup
    )
    .af-login-popup[class] {
    padding: 16px;
  }
}
</style>
