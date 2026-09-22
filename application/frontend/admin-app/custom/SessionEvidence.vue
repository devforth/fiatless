<template><span hidden aria-hidden="true"></span></template>

<script setup lang="ts">
import { watch } from "vue";
import { useCoreStore } from "@/stores/core";
import { SESSION_EVIDENCE_KEY, expiredSession, sessionEvidence } from "./sessionEvidence";

const core = useCoreStore();
watch(() => core.adminUser, (user) => {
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
}, { immediate: true, flush: "sync" });
</script>
