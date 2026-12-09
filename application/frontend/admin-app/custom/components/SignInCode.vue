<template>
  <!-- The two-factor plugin's pages: its card in the S frame, with the step's name and dots in place of the plugin's title. -->
  <SignInChrome :mode="mode" :target="modal" />
  <Teleport v-if="header" :to="header">
    <SignInHead :title="route.path === '/setup2fa' ? '2FA setup' : 'Enter code'" :step="2" />
  </Teleport>
</template>

<script setup lang="ts">
import { onBeforeUnmount, onMounted, ref, watchEffect } from "vue";
import { useI18n } from "vue-i18n";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import type { DeploymentMode } from "../shared/deploymentMode";
import { signInMessages } from "../lib/signIn";
import SignInChrome from "./SignInChrome.vue";
import SignInHead from "./SignInHead.vue";

defineProps<{ mode: DeploymentMode }>();
const route = useRoute();
const core = useCoreStore();
const { locale, mergeLocaleMessage } = useI18n({ useScope: "global" });
watchEffect(() => mergeLocaleMessage(locale.value, signInMessages(core.config?.rememberMeDuration)));

// The plugin draws its card after its own checks, so the frame waits for it.
const modal = ref<HTMLElement | null>(null);
const header = ref<HTMLElement | null>(null);
function find() {
  const card = document.querySelector<HTMLElement>(
    "#authentication-modal:is(.af-two-factors-confirmation, .af-two-factors-setup)",
  );
  modal.value = card;
  header.value = card?.querySelector<HTMLElement>(".af-2fa-header") ?? null;
}
let observer: MutationObserver | undefined;
onMounted(() => {
  find();
  observer = new MutationObserver(find);
  observer.observe(document.body, { childList: true, subtree: true });
});
onBeforeUnmount(() => observer?.disconnect());
</script>
