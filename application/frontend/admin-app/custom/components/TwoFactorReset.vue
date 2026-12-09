<template>
  <div v-if="mayReset" class="flex items-center cursor-pointer" @click="ask">
    <slot />
  </div>
</template>

<script setup lang="ts">
import { computed } from "vue";
import { useAdminforth } from "@/adminforth";
import { useCoreStore } from "@/stores/core";
import { can } from "../shared/can";

const props = defineProps<{ disabled?: boolean; meta?: unknown }>();
const emit = defineEmits<{ (e: "callAction", payload?: unknown): void }>();
const core = useCoreStore();
const { confirm } = useAdminforth();

// Rendering only: the action itself refuses without the key and on your own account.
const mayReset = computed(
  () => can(core.adminUser, "custom:twofa.reset") && String(core.record?.id) !== String(core.adminUser?.dbUser?.id),
);

async function ask() {
  if (props.disabled) return;
  const email = core.record?.email ?? "This account";
  const confirmed = await confirm({
    title: "Reset two-factor sign-in?",
    message: `${email} is signed out now and sets up a new authenticator at the next sign-in. Until then, whoever signs in with the password sets it up.`,
    yes: "Reset",
    no: "Cancel",
    dangerous: true,
  });
  if (confirmed) emit("callAction");
}
</script>
