<template>
  <!-- The AI clients settings page (src/mcp.ts MCP_SETTINGS_PAGE), over @adminforth/mcp's own routes. -->
  <section class="space-y-6 text-sm text-consoleText" aria-labelledby="ai-clients-title">
    <header class="space-y-1">
      <h2 id="ai-clients-title" class="m-0 text-base font-semibold">AI clients</h2>
      <p class="m-0 s-muted">
        Connect your own AI client over MCP. It acts as you: it reads what you can read, and changes nothing unless you
        give it full access.
      </p>
    </header>

    <p v-if="failure" role="alert" class="m-0 s-bad">{{ failure }}</p>

    <section v-if="url" aria-labelledby="ai-clients-connect" class="space-y-3">
      <h3 id="ai-clients-connect" class="m-0 font-semibold">Connect</h3>
      <dl class="m-0 grid grid-cols-[minmax(0,1fr)] gap-x-4 gap-y-3 sm:grid-cols-[max-content_minmax(0,1fr)]">
        <!-- Values wrap anywhere: a phone shows the whole URL and command, the copy button beside them. -->
        <dt class="s-muted">Server URL</dt>
        <dd class="m-0 flex min-w-0 items-start gap-2">
          <code class="min-w-0 [overflow-wrap:anywhere]">{{ url }}</code>
          <CopyValue :value="url" what="server URL" icon />
        </dd>
        <dt class="s-muted">Claude Code</dt>
        <dd class="m-0 min-w-0 space-y-1">
          <span class="flex min-w-0 items-start gap-2">
            <code class="min-w-0 [overflow-wrap:anywhere]">{{ claudeCode }}</code>
            <CopyValue :value="claudeCode" what="command" icon />
          </span>
          <p class="m-0 s-muted">Then run /mcp in Claude Code and sign in.</p>
        </dd>
        <dt class="s-muted">Claude Desktop</dt>
        <dd class="m-0">Settings, Connectors, Add custom connector: paste the server URL, then sign in.</dd>
        <dt class="s-muted">Other clients</dt>
        <dd class="m-0">
          <button type="button" class="s-btn" aria-haspopup="dialog" @click="openSecret">Create an auth secret…</button>
        </dd>
      </dl>
      <p class="m-0 s-muted">
        {{
          mayGrant
            ? "Every new connection reads only. Full access is given below, one connection at a time."
            : "Every connection of yours reads only: your role does not hold full access for AI clients."
        }}
      </p>
    </section>

    <section aria-labelledby="ai-clients-list" class="space-y-3">
      <h3 id="ai-clients-list" class="m-0 font-semibold">Your connections</h3>
      <p v-if="!loaded" role="status" class="m-0 s-muted">Loading…</p>
      <p v-else-if="!connections.length" class="m-0 s-muted">No AI client is connected.</p>
      <ul v-else class="m-0 list-none space-y-3 p-0">
        <li v-for="connection in connections" :key="connection.id" class="s-card space-y-3 p-4">
          <div class="flex flex-wrap items-center gap-x-3 gap-y-2">
            <span class="min-w-0 font-semibold [overflow-wrap:anywhere]">{{ connection.name }}</span>
            <span class="s-chip" :class="{ 's-bad': full(connection) }">{{
              full(connection) ? "Full access" : "Read only"
            }}</span>
            <span class="s-muted">{{ described(connection) }}</span>
            <span class="flex flex-wrap gap-2 sm:ml-auto">
              <!-- Each button names its connection to a screen reader: a list repeats them. -->
              <button
                v-if="mayGrant && !full(connection)"
                type="button"
                class="s-btn"
                aria-haspopup="dialog"
                @click="askFull(connection)"
              >
                Give full access…<span class="sr-only">{{ ` ${connection.name}` }}</span>
              </button>
              <button v-if="full(connection)" type="button" class="s-btn" @click="makeReadOnly(connection)">
                Make read-only<span class="sr-only">{{ ` ${connection.name}` }}</span>
              </button>
              <button type="button" class="s-btn" @click="revoke(connection)">
                Revoke<span class="sr-only">{{ ` ${connection.name}` }}</span>
              </button>
            </span>
          </div>
          <div v-if="full(connection)" role="note" :aria-label="`Full access of ${connection.name}`" class="s-warn">
            <ul class="m-0 list-disc space-y-1 pl-5">
              <li v-for="line in FULL_ACCESS_WARNING" :key="line">{{ line }}</li>
            </ul>
          </div>
        </li>
      </ul>
    </section>

    <Dialog ref="secretDialog" header="Create an auth secret" :buttons="secretButtons">
      <div class="space-y-3 text-sm text-consoleText">
        <template v-if="!secret">
          <label for="ai-secret-name" class="block">Name</label>
          <input
            id="ai-secret-name"
            v-model="secretName"
            class="s-field"
            type="text"
            autocomplete="off"
            spellcheck="false"
            aria-describedby="ai-secret-help"
            :aria-invalid="secretError ? 'true' : 'false'"
          />
          <p id="ai-secret-help" class="m-0 s-muted">
            The client and where it runs. It reads only; one secret per client.
          </p>
        </template>
        <template v-else>
          <p class="m-0 s-warn">Copy it now: it is not shown again. Keep it like a password.</p>
          <p class="m-0">Send it in each request's header: Authorization: Bearer, then the secret.</p>
          <CopyValue :value="secret" :shown="`${secret.slice(0, 12)}…`" what="auth secret" />
        </template>
        <p v-if="secretError" role="alert" class="m-0 s-bad">{{ secretError }}</p>
      </div>
    </Dialog>

    <Dialog ref="fullDialog" :header="`Give ${target?.name ?? 'this client'} full access?`" :buttons="fullButtons">
      <div class="space-y-3 text-sm text-consoleText">
        <ul class="m-0 list-disc space-y-1 pl-5">
          <li v-for="line in FULL_ACCESS_WARNING" :key="line">{{ line }}</li>
        </ul>
        <!-- The whole 44 px row is the target. -->
        <label class="flex min-h-[44px] cursor-pointer items-center gap-3">
          <input v-model="understood" type="checkbox" class="h-5 w-5 flex-none" />
          <span>I have read this, and my client asks me before every change.</span>
        </label>
        <p v-if="grantError" role="alert" class="m-0 s-bad">{{ grantError }}</p>
      </div>
    </Dialog>
  </section>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import { Dialog } from "@/afcl";
import { callAdminForthApi } from "@/utils";
import { useAdminforth } from "@/adminforth";
import CopyValue from "./CopyValue.vue";
import { FULL_ACCESS_WARNING, kindOf, lastClientOf, type AiClientConnection } from "../shared/aiClients";
import { formatConsoleDateTime } from "../shared/consoleDate";

type Listing = { authSecrets?: AiClientConnection[]; mcpUrl?: string; serverReadOnly?: boolean };
type Hideable = { hide: () => void };

const { confirm } = useAdminforth();
const connections = ref<AiClientConnection[]>([]);
const url = ref("");
// The server's answer: without custom:mcp.full every connection of this account reads only.
const serverReadOnly = ref(true);
const loaded = ref(false);
const failure = ref("");

const mayGrant = computed(() => !serverReadOnly.value);
const claudeCode = computed(() => `claude mcp add --transport http fiatless ${url.value}`);
const full = (connection: AiClientConnection) => !serverReadOnly.value && !connection.readOnly;

function described(connection: AiClientConnection): string {
  const client = lastClientOf(connection);
  const used = connection.lastUsedAt
    ? `last used ${formatConsoleDateTime(connection.lastUsedAt)}${client ? ` by ${client}` : ""}`
    : "never used";
  return `${kindOf(connection)} · ${used}`;
}

async function load() {
  try {
    const listing = (await callAdminForthApi({ method: "GET", path: "/mcp/auth-secrets" })) as Listing | undefined;
    if (!listing || !Array.isArray(listing.authSecrets)) throw new Error("no listing");
    connections.value = listing.authSecrets;
    url.value = listing.mcpUrl ?? "";
    serverReadOnly.value = listing.serverReadOnly !== false;
    failure.value = "";
  } catch {
    failure.value = "Your connections could not be read. Reload the page.";
  } finally {
    loaded.value = true;
  }
}

// A sign-in finishes in another tab, so the list reads again when this one comes back.
onMounted(() => {
  void load();
  window.addEventListener("focus", load);
});
onBeforeUnmount(() => window.removeEventListener("focus", load));

const refusalOf = (answer: unknown, fallback: string) => {
  const error = (answer as { error?: unknown } | undefined)?.error;
  return typeof error === "string" && error ? error : fallback;
};

const secretDialog = ref<{ open: () => void } | null>(null);
const secretName = ref("");
const secret = ref("");
const secretError = ref("");
const creating = ref(false);

function openSecret() {
  secretName.value = "";
  secret.value = "";
  secretError.value = "";
  secretDialog.value?.open();
}

async function createSecret() {
  if (creating.value) return;
  if (!secretName.value.trim()) {
    secretError.value = "Name the client this secret is for.";
    return;
  }
  creating.value = true;
  secretError.value = "";
  const answer = await callAdminForthApi({
    method: "POST",
    path: "/mcp/auth-secrets",
    body: { name: secretName.value.trim(), readOnly: true },
  }).catch(() => undefined);
  creating.value = false;
  const made = (answer as { secret?: unknown } | undefined)?.secret;
  if (typeof made === "string" && made) secret.value = made;
  else secretError.value = refusalOf(answer, "The secret was not created.");
  await load();
}

const secretButtons = computed(() =>
  secret.value
    ? [{ label: "Done", onclick: (dialog: Hideable): void => dialog.hide() }]
    : [
        { label: "Cancel", options: { variant: "secondary" }, onclick: (dialog: Hideable): void => dialog.hide() },
        { label: "Create", options: { loader: creating.value }, onclick: (): void => void createSecret() },
      ],
);

const fullDialog = ref<{ open: () => void } | null>(null);
const target = ref<AiClientConnection | null>(null);
const understood = ref(false);
const grantError = ref("");
const granting = ref(false);

function askFull(connection: AiClientConnection) {
  target.value = connection;
  understood.value = false;
  grantError.value = "";
  fullDialog.value?.open();
}

// The list is read again whatever the answer; the refusal, if any, is the caller's to show.
async function setAccess(connection: AiClientConnection, readOnly: boolean): Promise<string> {
  const answer = await callAdminForthApi({
    method: "PATCH",
    path: "/mcp/auth-secrets",
    body: { id: connection.id, readOnly },
  }).catch(() => undefined);
  await load();
  const refused = (answer as { error?: unknown } | undefined)?.error;
  return answer && !refused ? "" : refusalOf(answer, "The access was not changed.");
}

async function makeReadOnly(connection: AiClientConnection) {
  failure.value = await setAccess(connection, true);
}

async function grant(dialog: Hideable) {
  if (granting.value || !target.value) return;
  if (!understood.value) {
    grantError.value = "Tick the box first: full access is your decision.";
    return;
  }
  granting.value = true;
  try {
    grantError.value = await setAccess(target.value, false);
    if (!grantError.value) dialog.hide();
  } finally {
    granting.value = false;
  }
}

const fullButtons = computed(() => [
  { label: "Cancel", options: { variant: "secondary" }, onclick: (dialog: Hideable): void => dialog.hide() },
  {
    label: "Give full access",
    options: { variant: "danger", loader: granting.value },
    onclick: (dialog: Hideable): void => void grant(dialog),
  },
]);

async function revoke(connection: AiClientConnection) {
  const confirmed = await confirm({
    title: `Revoke ${connection.name}?`,
    message: "Its client loses access at once.",
    yes: "Revoke",
    no: "Cancel",
    dangerous: true,
  });
  if (!confirmed) return;
  const answer = await callAdminForthApi({
    method: "DELETE",
    path: "/mcp/auth-secrets",
    body: { id: connection.id },
  }).catch(() => undefined);
  await load();
  const refused = (answer as { error?: unknown } | undefined)?.error;
  failure.value = answer && !refused ? "" : refusalOf(answer, `${connection.name} was not revoked.`);
}
</script>
