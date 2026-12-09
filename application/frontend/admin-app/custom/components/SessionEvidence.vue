<template>
  <span hidden aria-hidden="true"></span>
  <!-- On every page, so the two-factor plugin's pages, which carry no header, get the sign-in frame here. -->
  <SignInCode v-if="CODE_STEP_PATHS.includes(route.path)" :mode="mode" />
</template>

<script setup lang="ts">
import { computed, watch } from "vue";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { resolveDeploymentMode, runtimeModeMeta } from "../shared/deploymentMode";
import { SESSION_EVIDENCE_KEY, expiredSession, sessionEvidence } from "../lib/sessionEvidence";
import { CODE_STEP_PATHS } from "../lib/signIn";
import SignInCode from "./SignInCode.vue";

const core = useCoreStore();
const route = useRoute();
const mode = computed(() => resolveDeploymentMode(runtimeModeMeta(core.config)));
watch(
  () => core.adminUser,
  (user) => {
    try {
      const evidence = sessionEvidence(user);
      if (evidence) {
        sessionStorage.setItem(SESSION_EVIDENCE_KEY, JSON.stringify(evidence));
      } else if (!expiredSession(sessionStorage.getItem(SESSION_EVIDENCE_KEY))) {
        // A logout or revocation before expiry must not read as the session timing out.
        sessionStorage.removeItem(SESSION_EVIDENCE_KEY);
      }
    } catch {
      // Storage may be unavailable. It is presentation evidence, never auth.
    }
  },
  { immediate: true, flush: "sync" },
);
</script>
