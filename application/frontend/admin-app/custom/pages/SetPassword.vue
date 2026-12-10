<template>
  <!-- A sign-in step (firstPassword.ts): a first password, printed to the log or given by an administrator, only sets
       the account's own. The S page column holds the sign-in card's width. -->
  <main class="mx-auto flex min-h-screen max-w-[1280px] items-center justify-center p-4">
    <form
      class="set-password w-full max-w-[400px] space-y-4 rounded-xl border border-consoleLine p-4 sm:p-6"
      @submit.prevent="submit"
    >
      <h1 class="m-0 text-xl font-semibold text-consoleText">Set your password</h1>
      <p class="s-muted m-0">
        You signed in with a first password. Choose your own; then sign in with it and set up an authenticator app.
      </p>
      <div>
        <label for="new-password" class="mb-1 block font-semibold text-consoleText">New password</label>
        <p id="new-password-rules" class="s-muted m-0 mb-2">
          At least 12 characters, with an uppercase letter, a lowercase letter and a digit.
        </p>
        <div class="flex gap-2">
          <input
            id="new-password"
            v-model="password"
            name="new-password"
            class="s-field min-w-0 flex-1"
            :type="shown ? 'text' : 'password'"
            autocomplete="new-password"
            required
            minlength="12"
            pattern="(?=.*[A-Z])(?=.*[a-z])(?=.*[0-9]).+"
            aria-describedby="new-password-rules"
          />
          <button
            type="button"
            class="s-btn"
            aria-label="Show password"
            :aria-pressed="shown"
            aria-controls="new-password"
            @click="shown = !shown"
          >
            Show
          </button>
        </div>
      </div>
      <p v-if="failure" role="alert" class="s-bad m-0">{{ failure }}</p>
      <div class="flex items-center gap-3">
        <button type="submit" class="s-btn s-btn-primary" :disabled="busy">Set password</button>
        <button type="button" class="s-btn" @click="toSignIn">Back to sign-in</button>
      </div>
    </form>
  </main>
</template>

<script setup lang="ts">
import { ref } from "vue";
import { useRouter } from "vue-router";
import adminforth from "@/adminforth";
import { useUserStore } from "@/stores/user";
import { callAdminForthApi } from "@/utils";

const router = useRouter();
const user = useUserStore();
const password = ref("");
const shown = ref(false);
const busy = ref(false);
const failure = ref("");

// The sign-in page marked this browser signed in on its way here; no session exists until the authenticator step.
function toSignIn() {
  user.unauthorize();
  void router.push({ name: "login" });
}

async function submit() {
  if (busy.value) return;
  busy.value = true;
  failure.value = "";
  const answer = await callAdminForthApi({
    path: "/first-password",
    method: "POST",
    body: { password: password.value },
    silentError: true,
  });
  busy.value = false;
  if (answer?.ok === true) {
    password.value = "";
    adminforth.alert({
      variant: "success",
      message: "Password set. Sign in with it; next you set up an authenticator app.",
    });
    toSignIn();
    return;
  }
  failure.value = typeof answer?.error === "string" ? answer.error : "The console could not be reached. Try again.";
}
</script>

<style scoped>
.set-password {
  background: #1c242d;
}
.set-password .s-field:user-invalid {
  border-color: #ff8a80;
}
</style>
