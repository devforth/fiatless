<template>
  <div class="fiatless-login-layout" :data-mode="mode">
    <aside class="fiatless-login-brand" aria-label="Fiatless deployment">
      <div class="fiatless-login-lockup">
        <svg viewBox="0 0 32 32" width="34" height="34" aria-hidden="true">
          <rect x="10" y="4" width="5" height="24" rx="1" fill="currentColor" />
          <rect x="10" y="4" width="16" height="5" rx="1" fill="currentColor" />
          <rect x="5" y="13" width="16" height="4.5" rx="1" fill="#6BA6FF" />
        </svg>
        <strong>Fiatless</strong><span>Console</span>
      </div>

      <div class="fiatless-login-statement">
        <h1>Payouts across five chains, and the proof behind every figure.</h1>
        <p>This console is a claim about the chains, not the chains themselves. Everything it shows you carries where it came from and how fresh it is.</p>
      </div>

      <div class="fiatless-login-environment">
        <p class="fiatless-login-eyebrow">You are signing in to</p>
        <div class="fiatless-login-host">
          <span class="fiatless-login-mode" :class="mode" :aria-label="`This deployment is ${label}`">
            <svg v-if="mode === 'mainnet'" width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.7" aria-hidden="true">
              <path d="M8 2.2 14.6 13.5H1.4L8 2.2Z" /><path d="M8 6.5v3.2M8 11.2v.7" />
            </svg>
            <span v-else class="fiatless-login-dot" aria-hidden="true"></span>
            {{ mode === 'mainnet' ? 'MAINNET' : label }}
          </span>
          <span class="fiatless-login-hostname">{{ host }}</span>
        </div>
        <p v-if="mode === 'mainnet'" class="fiatless-login-mainnet-warning">
          Actions here move <strong>real customer funds</strong>. Withdrawals sign against the live treasury and cannot be recalled.
        </p>
        <div class="fiatless-login-chains" aria-label="Supported chain families">
          <span v-for="chain in chains" :key="chain.id">
            <i :class="chainHue(chain.id)" aria-hidden="true"></i>{{ chain.name }}
          </span>
        </div>
        <p class="fiatless-login-environment-note">
          {{ mode === 'mainnet' ? 'Live networks. Verify this environment before you authenticate.' : 'Test networks only. Funds on this deployment have no mainnet value.' }}
        </p>
      </div>
    </aside>

    <header class="fiatless-login-heading">
      <h2>Sign in</h2>
      <p>Operator access to the Fiatless console.</p>
      <div v-if="endedSession || nextPath" class="fiatless-login-return" role="status">
        <strong>{{ endedSession ? endedSessionTitle : 'Sign in to continue' }}</strong>
        <p v-if="endedSession">
          Signed in {{ formatConsoleDateTime(new Date(endedSession.iat * 1000).toISOString()) }}.
          Expired {{ formatConsoleDateTime(new Date(endedSession.exp * 1000).toISOString()) }}.
          Sign in again to continue.
        </p>
        <template v-if="nextPath">
          <span class="fiatless-login-eyebrow">Where you were</span>
          <code>{{ nextPath }}</code>
          <p>You will be returned here after you sign in.</p>
        </template>
      </div>
    </header>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, watchEffect } from "vue";
import { useI18n } from "vue-i18n";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { chainHue } from "./chainHue";
import { deploymentModeLabel, resolveDeploymentMode } from "./deploymentMode";
import { formatConsoleDateTime } from "./consoleDate";
import { SESSION_EVIDENCE_KEY, expiredSession } from "./sessionEvidence";

const props = defineProps<{ meta?: { mode?: string } }>();
const core = useCoreStore();
const route = useRoute();
const { locale, mergeLocaleMessage } = useI18n({ useScope: "global" });
const mode = computed(() => resolveDeploymentMode(props.meta));
const label = computed(() => deploymentModeLabel(mode.value));
const host = window.location.host;
const endedSession = (() => {
  try { return expiredSession(sessionStorage.getItem(SESSION_EVIDENCE_KEY)); }
  catch { return null; }
})();
const endedHours = endedSession ? (endedSession.exp - endedSession.iat) / 3600 : null;
const endedSessionTitle = endedHours && Number.isInteger(endedHours)
  ? `Your ${endedHours}-hour session ended` : "Your session ended";
const nextPath = computed(() => typeof route.query.next === "string" && route.query.next.startsWith("/") && !route.query.next.startsWith("//") ? route.query.next : "");
const chains = [
  { id: "bitcoin", name: "Bitcoin" },
  { id: "ethereum", name: "Ethereum" },
  { id: "solana", name: "Solana" },
  { id: "tron", name: "Tron" },
  { id: "xrpl", name: "XRPL" },
];

// Keep the native authentication, password manager fields, and return route.
// Only its existing labels and presentation are customized through the injection.
watchEffect(() => {
  const duration = core.config?.rememberMeDuration || "12h";
  const readable = duration.replace(/h$/, " hours").replace(/d$/, " days").replace(/m$/, " minutes");
  mergeLocaleMessage(locale.value, {
    "Your password": "Password",
    "Remember me": `Keep me signed in for ${readable}`,
    "Login to your account": mode.value === "mainnet" ? "Sign in to mainnet" : "Sign in",
  });
});

let observer: MutationObserver | undefined;
onMounted(async () => {
  await nextTick();
  const modal = document.querySelector<HTMLElement>("#authentication-modal");
  if (!modal) return;
  let initializedRemember = false;
  let previousError: Element | null = null;
  let wasBusy = false;
  const enhanceNativeForm = () => {
    const email = modal.querySelector<HTMLInputElement>("input#username");
    const password = modal.querySelector<HTMLInputElement>("input#password");
    const emailLabel = modal.querySelector("label[for=username]");
    const visibility = password?.parentElement?.querySelector<HTMLButtonElement>("button");
    const remember = modal.querySelector<HTMLInputElement>('input[type="checkbox"]');
    const submit = modal.querySelector<HTMLButtonElement>('button[type="submit"]');
    const error = modal.querySelector<HTMLElement>(".af-login-modal-error");
    const busy = !!submit?.querySelector("svg");
    // AdminForth Input inherits id on its wrapper as well as its input. Keep
    // each label associated with the actual control, with one ID per field.
    for (const input of [email, password]) {
      if (input && input.parentElement?.id === input.id) input.parentElement.removeAttribute("id");
    }
    if (emailLabel && emailLabel.textContent !== "Email") emailLabel.textContent = "Email";
    if (email && email.type !== "email") email.type = "email";
    if (visibility) visibility.setAttribute("aria-label", password?.type === "password" ? "Show password" : "Hide password");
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
      // AdminForth retains the password on failure. Clear it through its own
      // input event so the visible field and the native Vue model stay in sync.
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
  observer.observe(modal, { childList: true, subtree: true, attributes: true, attributeFilter: ["type"] });
});
onUnmounted(() => observer?.disconnect());
</script>

<style>
/* The supported panelHeader injection spans the native modal's grid. All
   selectors are gated to this login component; authenticated pages are untouched. */
html.dark #authentication-modal:has(.fiatless-login-layout) {
  display: block; width: 100%; min-width: 0; height: 100dvh; max-height: none;
  background: #0e1318; border: 0; border-radius: 0; color: #e9eef4;
}
#authentication-modal:has(.fiatless-login-layout) > div {
  display: grid; grid-template-columns: minmax(0, 55fr) minmax(0, 45fr);
  grid-template-rows: minmax(48px, 1fr) auto auto auto minmax(48px, 1fr);
  width: 100%; max-width: none; min-height: 100dvh; max-height: none; padding: 0;
}
html.dark #authentication-modal:has(.fiatless-login-layout) .af-login-popup,
html.dark #authentication-modal:has(.fiatless-login-layout) .af-login-modal-header,
.fiatless-login-layout { display: contents; }
.fiatless-login-brand {
  grid-column: 1; grid-row: 1 / 6; display: flex; flex-direction: column; justify-content: space-between;
  gap: 64px; padding: 64px 72px; background: #0b1015; border-right: 1px solid #212b35;
}
.fiatless-login-lockup { display: flex; align-items: center; gap: 13px; font-size: 25px; letter-spacing: -.025em; }
.fiatless-login-lockup strong { font-weight: 600; }
.fiatless-login-lockup span { color: #85909c; }
.fiatless-login-lockup svg { flex-shrink: 0; }
.fiatless-login-statement { max-width: 580px; }
.fiatless-login-statement h1 { margin: 0; font-size: 40px; font-weight: 600; line-height: 1.18; letter-spacing: -.028em; }
.fiatless-login-statement p { margin: 18px 0 0; font-size: 15px; line-height: 1.65; color: #9aa7b4; }
.fiatless-login-environment { display: flex; flex-direction: column; gap: 14px; }
.fiatless-login-eyebrow { margin: 0; color: #85909c; font: 11px/1.5 ui-monospace, monospace; letter-spacing: .1em; text-transform: uppercase; }
.fiatless-login-host { display: flex; align-items: center; flex-wrap: wrap; gap: 12px; }
.fiatless-login-hostname { font: 13px/1.5 ui-monospace, monospace; color: #9aa7b4; overflow-wrap: anywhere; }
.fiatless-login-mode { display: inline-flex; align-items: center; gap: 7px; height: 30px; padding: 0 13px; border-radius: 999px; font-size: 13px; font-weight: 600; }
.fiatless-login-mode.testnet { color: #f2b45c; border: 1px solid #5c4620; background: #3a2e17; }
.fiatless-login-mode.mainnet { color: #ff8a80; border: 1px solid #7a342f; background: #46201e; border-radius: 4px; letter-spacing: .04em; }
.fiatless-login-dot { width: 6px; height: 6px; border-radius: 50%; background: currentColor; }
.fiatless-login-mainnet-warning { margin: 0; font-size: 13px; line-height: 1.6; }
.fiatless-login-chains { display: flex; flex-wrap: wrap; gap: 8px; }
.fiatless-login-chains > span { display: inline-flex; align-items: center; gap: 7px; min-height: 26px; padding: 0 10px; background: #151c23; border: 1px solid #2c3742; border-radius: 4px; color: #9aa7b4; font-size: 12px; }
.fiatless-login-chains i { width: 7px; height: 7px; border-radius: 2px; background: currentColor; }
.fiatless-login-environment-note { margin: 0; max-width: 600px; font-size: 12px; line-height: 1.6; color: #85909c; }
.fiatless-login-heading { grid-column: 2; grid-row: 2; margin: 0 72px 26px; max-width: 420px; }
.fiatless-login-heading h2 { margin: 0; font-size: 22px; line-height: 1.35; font-weight: 600; letter-spacing: -.015em; }
.fiatless-login-heading > p { margin: 7px 0 0; color: #9aa7b4; font-size: 13px; }
.fiatless-login-return { display: flex; flex-direction: column; gap: 6px; margin-top: 20px; padding: 12px 14px; background: #1c242d; border: 1px solid #2c3742; border-radius: 6px; font-size: 13px; }
.fiatless-login-return p { margin: 0; color: #9aa7b4; font-size: 12px; }
.fiatless-login-return code { overflow-wrap: anywhere; font-size: 12px; }
#authentication-modal:has(.fiatless-login-layout) .af-login-modal-body { grid-column: 2; grid-row: 4; padding: 0; margin: 0 72px; width: auto; max-width: 420px; }
#authentication-modal:has(.fiatless-login-layout) form { display: flex; flex-direction: column; gap: 18px; }
#authentication-modal:has(.fiatless-login-layout) form > * { margin-top: 0; margin-bottom: 0; }
#authentication-modal:has(.fiatless-login-layout) form > div > label { margin-bottom: 7px; color: #e9eef4; font-size: 13px; font-weight: 500; }
html.dark #authentication-modal:has(.fiatless-login-layout) input:not([type=checkbox]) { width: 100%; min-width: 0; height: 40px; padding: 0 12px; color: #e9eef4; background: #151c23; border: 1px solid #66737f; border-radius: 4px; font-size: 14px; }
html.dark #authentication-modal:has(.fiatless-login-layout) input#password { padding-right: 44px; }
html.dark #authentication-modal:has(.fiatless-login-layout) input:not([type=checkbox]):focus { border-color: #7fb3ff; box-shadow: 0 0 0 2px #7fb3ff52; outline: none; }
#authentication-modal:has(.fiatless-login-layout) .afcl-input-wrapper button { display: flex; align-items: center; justify-content: center; min-width: 32px; min-height: 32px; border-radius: 4px; color: #9aa7b4; }
#authentication-modal:has(.fiatless-login-layout) .afcl-checkbox { height: auto; min-height: 24px; }
#authentication-modal:has(.fiatless-login-layout) .afcl-checkbox label { font-size: 13px; font-weight: 400; }
html.dark #authentication-modal:has(.fiatless-login-layout) button[type=submit] { height: 40px; margin-top: 4px; border: 0; border-radius: 4px; background: #6ba6ff; color: #0b1015; font-size: 14px; font-weight: 600; box-shadow: none; }
html.dark #authentication-modal:has(.fiatless-login-layout) button[type=submit]:hover { background: #8ab9ff; }
#authentication-modal:has(.fiatless-login-layout) button:focus-visible { outline: 2px solid #7fb3ff; outline-offset: 3px; }
#authentication-modal:has(.fiatless-login-layout) form > div[role=alert] { order: 1; align-items: flex-start; gap: 11px; margin-top: 8px; padding: 18px 0 0; border: 0; border-top: 1px solid #212b35; border-radius: 0; background: transparent; color: #9aa7b4; font-size: 12px; line-height: 1.6; }
#authentication-modal:has(.fiatless-login-layout) form > div[role=alert] > svg { margin: 2px 0 0; width: 15px; height: 15px; }
html.dark #authentication-modal:has(.fiatless-login-layout) .af-login-modal-error { grid-column: 2; grid-row: 3; position: static; margin: 0 72px 18px; max-width: 420px; padding: 12px 14px; border: 1px solid #5c2f2c; border-radius: 6px; background: #221619; color: #ffb4ae; font-size: 13px; box-shadow: none; }
html.dark #authentication-modal:has(.fiatless-login-layout) input[aria-invalid=true] { border-color: #c2544c; }
#authentication-modal:has(.fiatless-login-layout[data-mode=mainnet]) > div { border-top: 5px solid #ff8a80; }
@media (max-width: 1100px) {
  .fiatless-login-brand { padding: 48px 40px; }
  .fiatless-login-statement h1 { font-size: 34px; }
  .fiatless-login-heading, #authentication-modal:has(.fiatless-login-layout) .af-login-modal-body,
  html.dark #authentication-modal:has(.fiatless-login-layout) .af-login-modal-error { margin-left: 40px; margin-right: 40px; }
}
@media (max-width: 760px) {
  #authentication-modal:has(.fiatless-login-layout) > div { grid-template-columns: minmax(0, 1fr); grid-template-rows: auto auto auto auto minmax(32px, 1fr); }
  .fiatless-login-brand { grid-column: 1; grid-row: 1; gap: 28px; padding: 28px 24px; border-right: 0; border-bottom: 1px solid #212b35; }
  .fiatless-login-lockup { font-size: 22px; }
  .fiatless-login-statement { display: none; }
  .fiatless-login-heading { grid-column: 1; margin: 28px 24px 24px; }
  #authentication-modal:has(.fiatless-login-layout) .af-login-modal-body,
  html.dark #authentication-modal:has(.fiatless-login-layout) .af-login-modal-error { grid-column: 1; margin-left: 24px; margin-right: 24px; max-width: none; }
  html.dark #authentication-modal:has(.fiatless-login-layout) input:not([type=checkbox]) { height: 44px; font-size: 16px; }
  html.dark #authentication-modal:has(.fiatless-login-layout) button[type=submit] { height: 44px; }
}
</style>
