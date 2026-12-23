<template>
  <main class="console-page">
    <PageHeader title="Webhooks">
      <template v-if="mayManage && state === 'ready' && tab === 'endpoints'" #actions>
        <button type="button" class="s-btn webhooks-add-btn" aria-haspopup="dialog" @click="ask('add')">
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
          >
            <path :d="ICONS.plus" />
          </svg>
          Add endpoint
        </button>
      </template>
    </PageHeader>
    <div class="console-stack">
      <p role="status" class="sr-only">{{ live }}</p>
      <p v-if="!mayRead" class="s-muted m-0">Ask an administrator for access.</p>
      <p v-else-if="state === 'loading'" role="status" class="webhooks-state s-muted">Loading…</p>
      <div v-else-if="state === 'error' || !page" role="alert" class="webhooks-state">
        <p class="webhooks-error">
          <svg
            width="20"
            height="20"
            viewBox="0 0 24 24"
            fill="none"
            stroke="#FF8A80"
            stroke-width="2"
            stroke-linecap="round"
            stroke-linejoin="round"
            aria-hidden="true"
          >
            <path :d="ICONS.failed" /></svg
          ><span><span class="sr-only">Error: </span>Webhooks could not be read</span>
        </p>
        <button type="button" class="s-btn" @click="read()">Try again</button>
      </div>
      <template v-else>
        <Segmented v-model="tab" label="Show" :options="TABS" class="self-start" />
        <WebhookDeliveries v-if="tab === 'deliveries'" :endpoints="page.endpoints" :catalog="page.catalog" />
        <section v-show="tab === 'endpoints'" aria-labelledby="webhooks-endpoints" class="s-list">
          <div class="s-list-head">
            <div class="webhooks-titles">
              <h2 id="webhooks-endpoints" class="s-list-title">Endpoints</h2>
              <p class="s-muted s-num m-0">{{ active }} of {{ page.catalog.endpoint_limit }} active</p>
            </div>
          </div>
          <p v-if="rows.length === 0" class="webhooks-empty s-muted">No endpoints yet</p>
          <div v-else class="webhooks-scroll">
            <div role="table" aria-labelledby="webhooks-endpoints" class="webhooks-table">
              <div role="rowgroup">
                <div role="row" class="webhooks-grid webhooks-head">
                  <span role="columnheader">URL</span>
                  <span role="columnheader">Status</span>
                  <span role="columnheader">Events</span>
                  <span role="columnheader" class="s-end">Created</span>
                  <span aria-hidden="true"></span>
                </div>
              </div>
              <div role="rowgroup">
                <template v-for="row in rows" :key="row.id">
                  <div role="row" class="webhooks-grid webhooks-row">
                    <span role="rowheader" class="webhooks-url">
                      <button
                        type="button"
                        class="webhooks-go"
                        :class="{ 's-muted': !row.active }"
                        :aria-expanded="open === row.id ? 'true' : 'false'"
                        :aria-controls="`endpoint-${row.id}`"
                        @click="toggle(row.id)"
                      >
                        <span class="webhooks-clip">{{ row.url }}</span>
                      </button>
                      <span v-if="row.plain" class="webhooks-plain s-muted"
                        ><svg
                          width="16"
                          height="16"
                          viewBox="0 0 24 24"
                          fill="none"
                          stroke="currentColor"
                          stroke-width="2"
                          stroke-linecap="round"
                          stroke-linejoin="round"
                          aria-hidden="true"
                        >
                          <path :d="ICONS.unlocked" /></svg
                        >Not encrypted</span
                      >
                    </span>
                    <span role="cell" class="webhooks-st flex items-center"><StatusMark v-bind="row.mark" /></span>
                    <span
                      role="cell"
                      class="webhooks-ev s-num"
                      :class="{ 's-muted': !row.active }"
                      :title="row.eventsTitle || undefined"
                      >{{ row.eventsWord }}</span
                    >
                    <span role="cell" class="webhooks-when">{{ row.created }}</span>
                    <svg
                      class="s-chevron"
                      width="16"
                      height="16"
                      viewBox="0 0 24 24"
                      fill="none"
                      stroke="currentColor"
                      stroke-width="2"
                      stroke-linecap="round"
                      stroke-linejoin="round"
                      aria-hidden="true"
                    >
                      <path :d="open === row.id ? ICONS.up : ICONS.down" />
                    </svg>
                  </div>
                  <div v-if="open === row.id" role="row">
                    <div :id="`endpoint-${row.id}`" role="cell" class="webhooks-strip">
                      <dl class="webhooks-facts">
                        <div class="webhooks-fact">
                          <dt class="s-muted">Description</dt>
                          <dd :class="row.description ? 'font-semibold' : 's-muted'">
                            {{ row.description || "None" }}
                          </dd>
                        </div>
                        <template v-if="!row.actable">
                          <div v-for="group in row.groups" :key="group.label" class="webhooks-fact webhooks-wide">
                            <dt class="s-muted">{{ group.label }}</dt>
                            <dd class="font-semibold">{{ group.types.join(", ") }}</dd>
                          </div>
                        </template>
                      </dl>
                      <template v-if="row.actable && draft">
                        <div class="webhooks-actions">
                          <button type="button" class="s-btn" aria-haspopup="dialog" @click="ask('rotate', row)">
                            Rotate secret<span class="sr-only"> of {{ row.host }}</span>
                          </button>
                          <button type="button" class="s-btn" aria-haspopup="dialog" @click="ask('disable', row)">
                            Disable<span class="sr-only"> {{ row.host }}</span>
                          </button>
                        </div>
                        <WebhookEvents
                          v-model="draft"
                          class="webhooks-wide"
                          :label="`Events of ${row.host}`"
                          :types="page.catalog.event_types"
                        />
                        <div v-if="!draft.all || changed(row)" class="webhooks-save">
                          <p v-if="eventsError" role="alert" class="webhooks-alert s-bad">{{ eventsError }}</p>
                          <button
                            type="button"
                            class="s-btn"
                            :class="{ 's-btn-primary': changed(row), 'webhooks-wait': !changed(row) }"
                            :aria-disabled="!changed(row) || busy"
                            @click="saveEvents(row)"
                          >
                            Save<span class="sr-only"> events of {{ row.host }}</span>
                          </button>
                        </div>
                      </template>
                    </div>
                  </div>
                </template>
              </div>
            </div>
          </div>
          <p v-if="page.more_disabled" class="webhooks-empty s-muted">Older disabled endpoints are not listed</p>
        </section>

        <section v-show="tab === 'endpoints'" aria-labelledby="webhooks-private" class="s-card">
          <h2 id="webhooks-private" class="s-list-title">Private addresses</h2>
          <div class="webhooks-line">
            <p id="webhooks-block" class="m-0 font-medium">Block private addresses</p>
            <button
              v-if="mayConfigure"
              type="button"
              role="switch"
              class="webhooks-switch"
              :aria-checked="setting.block ? 'true' : 'false'"
              aria-labelledby="webhooks-block"
              @click="editSetting({ block: !setting.block })"
            >
              <span aria-hidden="true" class="webhooks-track" :class="{ 'webhooks-on': setting.block }"
                ><span class="webhooks-knob"></span
              ></span>
            </button>
            <p v-else class="webhooks-locked s-muted">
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
              >
                <path :d="ICONS.lock" /></svg
              ><span class="sr-only">Read only: </span>{{ setting.block ? "On" : "Off" }}
            </p>
          </div>
          <div v-if="!setting.block" class="webhooks-allow">
            <p id="webhooks-allowed" class="s-muted m-0">Allowed<span class="sr-only"> private addresses</span></p>
            <ul role="list" aria-labelledby="webhooks-allowed" class="webhooks-chips">
              <li
                v-for="entry in setting.allowlist"
                :key="entry"
                class="webhooks-chip"
                :class="{ 'webhooks-chip-x': mayConfigure }"
              >
                <span class="s-num">{{ shownEntry(entry) }}</span>
                <button
                  v-if="mayConfigure"
                  type="button"
                  class="s-icon-btn webhooks-x"
                  :aria-label="`Remove ${shownEntry(entry)}`"
                  @click="removeEntry(entry, $event)"
                >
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
                  >
                    <path :d="ICONS.x" />
                  </svg>
                </button>
              </li>
              <li v-if="setting.allowlist.length === 0" class="webhooks-none s-muted">None</li>
            </ul>
            <form v-if="mayConfigure" class="webhooks-add" novalidate @submit.prevent="addEntry">
              <label for="webhooks-entry" class="sr-only">IP address or CIDR range to allow</label>
              <input
                id="webhooks-entry"
                ref="entryField"
                v-model="entry"
                class="s-field webhooks-entry"
                type="text"
                autocomplete="off"
                spellcheck="false"
                placeholder="IP address or CIDR"
                :aria-invalid="settingError !== ''"
                :aria-describedby="settingError ? 'webhooks-setting-error' : undefined"
              />
              <button type="submit" class="s-btn">Add<span class="sr-only"> to the allowed list</span></button>
            </form>
          </div>
          <p v-if="settingError" id="webhooks-setting-error" role="alert" class="webhooks-alert webhooks-pad s-bad">
            {{ settingError }}
          </p>
          <div v-if="mayConfigure && (!setting.block || settingChanged)" class="webhooks-foot">
            <button
              type="button"
              class="s-btn"
              :class="{ 's-btn-primary': settingChanged, 'webhooks-wait': !settingChanged }"
              :aria-disabled="!settingChanged || busy"
              @click="saveSetting"
            >
              Save
            </button>
          </div>
        </section>
      </template>
    </div>

    <dialog
      ref="dialogEl"
      class="webhooks-dialog"
      aria-labelledby="webhooks-dialog-title"
      @cancel="busy && $event.preventDefault()"
      @close="dialog = null"
    >
      <template v-if="dialog">
        <div class="webhooks-dialog-head">
          <h2 id="webhooks-dialog-title" class="webhooks-dialog-title">{{ TITLES[dialog.kind] }}</h2>
          <button type="button" class="s-icon-btn" aria-label="Close" :disabled="busy" @click="dismiss">
            <svg
              width="20"
              height="20"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              stroke-width="2"
              stroke-linecap="round"
              stroke-linejoin="round"
              aria-hidden="true"
            >
              <path :d="ICONS.x" />
            </svg>
          </button>
        </div>
        <form class="webhooks-dialog-body" novalidate @submit.prevent="submit">
          <template v-if="dialog.kind === 'add'">
            <div>
              <label for="webhooks-url" class="webhooks-label">URL</label>
              <input
                id="webhooks-url"
                v-model="form.url"
                class="s-field"
                type="url"
                autocomplete="off"
                spellcheck="false"
                placeholder="https://"
                autofocus
                :aria-describedby="unencrypted(form.url) ? 'webhooks-url-note' : undefined"
              />
              <p v-if="unencrypted(form.url)" id="webhooks-url-note" class="webhooks-note s-muted">
                Not encrypted: event bodies cross in clear text
              </p>
            </div>
            <div>
              <label for="webhooks-description" class="webhooks-label">Description</label>
              <input
                id="webhooks-description"
                v-model="form.description"
                class="s-field"
                type="text"
                autocomplete="off"
                maxlength="255"
              />
            </div>
            <WebhookEvents v-model="form.choice" label="Events" :types="page?.catalog.event_types ?? []" />
          </template>
          <p
            v-else-if="dialog.kind === 'rotate' || dialog.kind === 'disable' || dialog.kind === 'already'"
            class="webhooks-confirm"
          >
            <span class="font-semibold">{{ dialog.url }}</span>
            <span class="s-muted">{{ LINES[dialog.kind] }}</span>
          </p>
          <template v-else-if="dialog.kind === 'secret'">
            <p class="webhooks-secret s-num">{{ dialog.secret }}</p>
            <p class="webhooks-shown">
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
              >
                <path :d="ICONS.warning" /></svg
              ><span><span class="sr-only">Warning: </span>Shown once. Store it now.</span>
            </p>
          </template>
          <p v-if="failure" role="alert" class="webhooks-alert s-bad">{{ failure }}</p>
          <div class="webhooks-dialog-actions">
            <CopyValue v-if="dialog.kind === 'secret'" :value="dialog.secret" what="secret" />
            <button
              v-if="ASKING.includes(dialog.kind)"
              type="button"
              class="s-btn"
              :disabled="busy"
              :autofocus="dialog.kind !== 'add'"
              @click="dismiss"
            >
              Cancel
            </button>
            <button
              type="submit"
              class="s-btn"
              :class="dialog.kind === 'disable' ? 'webhooks-danger' : 's-btn-primary'"
              :disabled="busy"
              :aria-busy="busy"
            >
              {{ GO[dialog.kind] }}
            </button>
          </div>
        </form>
      </template>
    </dialog>
  </main>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, ref } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useCoreStore } from "@/stores/core";
import CopyValue from "../components/CopyValue.vue";
import PageHeader from "../components/PageHeader.vue";
import Segmented from "../components/Segmented.vue";
import StatusMark from "../components/StatusMark.vue";
import WebhookDeliveries from "../components/WebhookDeliveries.vue";
import WebhookEvents from "../components/WebhookEvents.vue";
import { can, canAny } from "../shared/can";
import { consoleReply, errorMessageOf } from "../shared/api";
import {
  WEBHOOK_DOORS,
  allowlistEntryError,
  choiceChanged,
  choiceOf,
  endpointCreated,
  endpointUrlError,
  eventGroups,
  eventsOf,
  eventsWord,
  hostOf,
  privateAddressesRequest,
  shownEntry,
  unencrypted,
  type EventChoice,
  type PrivateAddresses,
  type WebhookCatalog,
  type WebhookEndpoint,
} from "../shared/webhooks";

const ICONS = {
  plus: "M12 5v14M5 12h14",
  failed: "M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM9 9l6 6M15 9l-6 6",
  down: "M6 9.5l6 6 6-6",
  up: "M6 14.5l6-6 6 6",
  lock: "M7 11V8a5 5 0 0 1 10 0v3M5 11h14v10H5z",
  unlocked: "M7 11V8a5 5 0 0 1 9.6-2M5 11h14v10H5z",
  warning: "M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2",
  x: "M6 6l12 12M18 6 6 18",
};
type Kind = "add" | "secret" | "rotate" | "disable" | "already";
const TITLES: Record<Kind, string> = {
  add: "Add endpoint",
  secret: "Signing secret",
  rotate: "Rotate secret?",
  disable: "Disable endpoint?",
  already: "Already added",
};
const GO: Record<Kind, string> = { add: "Add", secret: "Done", rotate: "Rotate", disable: "Disable", already: "Done" };
const LINES: Partial<Record<Kind, string>> = {
  rotate: "The old secret stops at once",
  disable: "Cannot be enabled again",
  already: "Its description and events were saved",
};
const ASKING: Kind[] = ["add", "rotate", "disable"];

// A routed page gets no adminUser prop, so read the store; this only decides rendering, the routes enforce the keys.
const core = useCoreStore();
const mayRead = computed(() => canAny(core.adminUser, Object.values(WEBHOOK_DOORS)));
const mayManage = computed(() => can(core.adminUser, WEBHOOK_DOORS.manage));
const mayConfigure = computed(() => can(core.adminUser, WEBHOOK_DOORS.privateAddresses));

const TABS = [
  { id: "endpoints", label: "Endpoints" },
  { id: "deliveries", label: "Deliveries" },
];
const route = useRoute();
const router = useRouter();
// The address holds the tab: ?tab=, or the deliveries' old path, whose entry names it in its meta.
const tab = computed<string>({
  get: () => ((route.query.tab ?? route.meta.tab) === "deliveries" ? "deliveries" : "endpoints"),
  set: (value) => void router.replace({ query: { ...route.query, tab: value } }),
});

type Answer = {
  endpoints: WebhookEndpoint[];
  more_disabled: boolean;
  catalog: WebhookCatalog;
  private_addresses: PrivateAddresses;
};
const state = ref<"loading" | "error" | "ready">("loading");
const page = ref<Answer | null>(null);
const live = ref("");
const busy = ref(false);
const open = ref<string | null>(null);
const draft = ref<EventChoice | null>(null);
const eventsError = ref("");
const setting = ref<PrivateAddresses>({ block: true, allowlist: [] });
const entry = ref("");
const entryField = ref<HTMLInputElement | null>(null);
const settingError = ref("");
const dialogEl = ref<HTMLDialogElement | null>(null);
const dialog = ref<{ kind: Kind; id: string; url: string; secret: string } | null>(null);
const form = ref({ url: "", description: "", choice: choiceOf(null) as EventChoice });
const failure = ref("");

const active = computed(() => page.value?.endpoints.filter((endpoint) => endpoint.status === "active").length ?? 0);
const rows = computed(() =>
  (page.value?.endpoints ?? []).map((endpoint) => {
    const isActive = endpoint.status === "active";
    const groups = eventGroups(endpoint.events ?? []);
    return {
      ...endpoint,
      active: isActive,
      host: hostOf(endpoint.url),
      plain: unencrypted(endpoint.url),
      created: endpointCreated(endpoint.created_at),
      eventsWord: eventsWord(endpoint.events),
      eventsTitle: endpoint.events
        ? `${eventsWord(endpoint.events)}: ${groups.map((group) => group.label).join(", ")}`
        : "",
      // A healthy endpoint is a grey check with no word; a disabled one stays listed, as endpoints are never deleted.
      mark: isActive
        ? { tone: "ok" as const, quiet: "Active" }
        : { tone: "ok" as const, word: "Disabled", icon: "idle" as const },
      actable: isActive && mayManage.value,
      groups,
    };
  }),
);
type Row = (typeof rows.value)[number];

const changed = (row: Row) =>
  draft.value !== null && choiceChanged(draft.value, row.events, page.value?.catalog.event_types ?? []);
const settingChanged = computed(() => {
  const saved = page.value?.private_addresses;
  if (!saved) return false;
  return (
    setting.value.block !== saved.block ||
    (!setting.value.block && setting.value.allowlist.join(" ") !== saved.allowlist.join(" "))
  );
});

const post = (path: string, body: unknown = {}) =>
  consoleReply("POST", `/webhooks/${path}`, body).catch((error: unknown) => ({
    ok: false,
    status: 0,
    body: { error: error instanceof Error ? error.message : "The console could not be reached" },
  }));

// quiet: after a change, keeping the page on a failed read; an unsaved private-address edit survives it unless asked.
async function read(quiet = false, keepEdit = quiet) {
  if (!mayRead.value) return;
  try {
    const reply = await consoleReply("GET", "/webhooks");
    const body = reply.body as Answer;
    if (!reply.ok || !Array.isArray(body?.endpoints)) throw new Error("webhooks");
    const edited = keepEdit && settingChanged.value;
    page.value = body;
    if (!edited)
      setting.value = { block: body.private_addresses.block, allowlist: [...body.private_addresses.allowlist] };
    if (open.value && !body.endpoints.some((endpoint) => endpoint.id === open.value)) open.value = null;
    state.value = "ready";
  } catch {
    if (!quiet || state.value !== "ready") state.value = "error";
  }
}

// One strip at a time; it edits a draft that starts from what the endpoint has.
function toggle(id: string) {
  open.value = open.value === id ? null : id;
  const row = rows.value.find((candidate) => candidate.id === open.value);
  draft.value = row ? choiceOf(row.events) : null;
  eventsError.value = "";
}

async function saveEvents(row: Row) {
  if (!draft.value || !changed(row) || busy.value) return;
  const events = eventsOf(draft.value, page.value?.catalog.event_types ?? []);
  if (!events.ok) {
    eventsError.value = events.error;
    return;
  }
  busy.value = true;
  const answer = await post(`endpoints/${row.id}/events`, { events: events.events });
  busy.value = false;
  if (!answer.ok) {
    eventsError.value = errorMessageOf(answer.body, answer.status);
    return;
  }
  eventsError.value = "";
  live.value = "Saved.";
  await read(true);
  draft.value = choiceOf(rows.value.find((candidate) => candidate.id === row.id)?.events ?? null);
}

// Dialogs: add, the secret shown once, a confirmation before rotating or disabling. Native and modal: Esc closes it and
// focus returns to the button that opened it.
async function ask(kind: Kind, row?: Row) {
  failure.value = "";
  if (kind === "add") form.value = { url: "", description: "", choice: choiceOf(null) };
  dialog.value = { kind, id: row?.id ?? "", url: row?.url ?? "", secret: "" };
  await nextTick();
  if (dialogEl.value && !dialogEl.value.open) dialogEl.value.showModal();
}

function dismiss() {
  if (!busy.value) dialogEl.value?.close();
}

async function show(next: { kind: Kind; id: string; url: string; secret: string }) {
  failure.value = "";
  dialog.value = next;
  await nextTick();
  dialogEl.value?.querySelector<HTMLButtonElement>("button[type=submit]")?.focus();
}

async function submit() {
  const current = dialog.value;
  if (!current || busy.value) return;
  if (current.kind === "secret" || current.kind === "already") {
    dismiss();
    return;
  }
  let path: string;
  let body: unknown = {};
  if (current.kind === "add") {
    const url = form.value.url.trim();
    const events = eventsOf(form.value.choice, page.value?.catalog.event_types ?? []);
    failure.value = endpointUrlError(url) || (events.ok ? "" : events.error);
    if (!failure.value && page.value && active.value >= page.value.catalog.endpoint_limit)
      failure.value = `Limit is ${page.value.catalog.endpoint_limit} active endpoints`;
    if (failure.value || !events.ok) return;
    path = "endpoints";
    body = { url, description: form.value.description.trim(), events: events.events };
  } else {
    path = `endpoints/${current.id}/${current.kind === "rotate" ? "rotate-secret" : "disable"}`;
  }
  busy.value = true;
  const answer = await post(path, body);
  busy.value = false;
  if (!answer.ok) {
    failure.value = errorMessageOf(answer.body, answer.status);
    return;
  }
  const endpoint = answer.body as WebhookEndpoint;
  void read(true);
  if (current.kind === "disable") {
    live.value = "Endpoint disabled.";
    dismiss();
  } else if (typeof endpoint.secret === "string") {
    live.value = current.kind === "add" ? "Endpoint added." : "Secret rotated.";
    await show({ kind: "secret", id: endpoint.id, url: endpoint.url, secret: endpoint.secret });
  } else {
    // The URL of an active endpoint: the backend set what the dialog sent and gave no secret.
    await show({ kind: "already", id: endpoint.id, url: endpoint.url, secret: "" });
  }
}

function editSetting(change: Partial<PrivateAddresses>) {
  setting.value = { ...setting.value, ...change };
  settingError.value = "";
}

function addEntry() {
  const value = entry.value.trim().toLowerCase();
  settingError.value = allowlistEntryError(value, setting.value.allowlist);
  if (settingError.value) return;
  editSetting({ allowlist: [...setting.value.allowlist, value] });
  entry.value = "";
  live.value = `Added ${value}.`;
}

// A keyboard press that removes its own button hands the focus on: to the chip before, or to the field.
function removeEntry(value: string, event: MouseEvent) {
  const item = (event.currentTarget as HTMLElement | null)?.closest("li");
  const before = item?.previousElementSibling?.querySelector<HTMLButtonElement>("button") ?? null;
  editSetting({ allowlist: setting.value.allowlist.filter((kept) => kept !== value) });
  live.value = `Removed ${shownEntry(value)}.`;
  if (event.detail === 0) void nextTick(() => (before ?? entryField.value)?.focus());
}

async function saveSetting() {
  const saved = page.value?.private_addresses;
  if (!saved || !settingChanged.value || busy.value) return;
  busy.value = true;
  const answer = await post("private-addresses", privateAddressesRequest(setting.value, saved));
  busy.value = false;
  if (!answer.ok) {
    settingError.value = errorMessageOf(answer.body, answer.status);
    return;
  }
  settingError.value = "";
  entry.value = "";
  live.value = "Saved.";
  await read(true, false);
}

onMounted(() => void read());
</script>

<style scoped>
.webhooks-state {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 16px;
  min-height: 72px;
  box-sizing: border-box;
  margin: 0;
  padding: 12px 16px;
  border-radius: 10px;
  background: #151c23;
}
.webhooks-error {
  flex: 1 1 260px;
  min-width: 0;
  margin: 0;
  display: flex;
  align-items: center;
  gap: 12px;
  font-weight: 600;
}
.webhooks-titles {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 0 12px;
}
.webhooks-empty {
  margin: 0;
  padding: 16px;
  border-top: 1px solid #212b35;
}
.webhooks-scroll {
  overflow-x: auto;
}
.webhooks-table {
  min-width: 720px;
}
.webhooks-grid {
  display: grid;
  grid-template-columns: minmax(0, 2.4fr) minmax(0, 1fr) minmax(0, 1fr) minmax(0, 0.8fr) 16px;
  align-items: center;
  gap: 16px;
}
.webhooks-head {
  padding: 0 16px 8px;
  color: #9aa7b4;
}
.webhooks-row {
  position: relative;
  min-height: 52px;
  padding: 0 16px;
  box-sizing: border-box;
  border-top: 1px solid #212b35;
}
.webhooks-row:hover {
  background: #1c242d;
}
.webhooks-url {
  display: flex;
  align-items: center;
  gap: 4px 12px;
  min-width: 0;
}
/* The URL is the row's button; the click area is the whole row. */
.webhooks-go {
  display: inline-flex;
  align-items: center;
  min-width: 44px;
  max-width: 100%;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: #e9eef4;
  font: inherit;
  font-weight: 500;
  text-align: left;
  cursor: pointer;
}
.webhooks-go::after {
  content: "";
  position: absolute;
  inset: 0;
}
.webhooks-clip {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.webhooks-plain {
  display: inline-flex;
  flex: none;
  align-items: center;
  gap: 6px;
  white-space: nowrap;
}
.webhooks-when {
  text-align: right;
  color: #9aa7b4;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.webhooks-strip {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-end;
  justify-content: space-between;
  gap: 12px 24px;
  padding: 4px 16px 16px;
}
.webhooks-facts {
  flex: 1 1 320px;
  min-width: 0;
  margin: 0;
  display: flex;
  flex-wrap: wrap;
  gap: 16px 24px;
}
.webhooks-fact {
  flex: 0 1 200px;
  min-width: 0;
}
.webhooks-fact dd {
  margin: 0;
  overflow-wrap: anywhere;
}
.webhooks-wide {
  flex: 1 1 100%;
}
.webhooks-actions {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}
.webhooks-save {
  flex: 1 1 100%;
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: flex-end;
  gap: 8px 16px;
}
.webhooks-alert {
  margin: 0;
}
.webhooks-save .webhooks-alert {
  margin-right: auto;
}
/* A button that waits for a change reads as muted, not as an action. */
.webhooks-wait[class] {
  color: #9aa7b4;
  cursor: default;
}
.webhooks-line {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  min-height: 56px;
  box-sizing: border-box;
  padding: 6px 16px;
  border-top: 1px solid #212b35;
}
.webhooks-switch {
  display: inline-flex;
  align-items: center;
  justify-content: flex-end;
  flex: none;
  width: 52px;
  height: 44px;
  padding: 0;
  border: 0;
  border-radius: 8px;
  background: transparent;
  cursor: pointer;
}
/* The switch says its state by where the knob sits and by its fill, not by a hue. */
.webhooks-track {
  display: block;
  box-sizing: border-box;
  width: 36px;
  height: 20px;
  padding: 2px;
  border: 1px solid #6b7785;
  border-radius: 10px;
}
.webhooks-knob {
  display: block;
  width: 14px;
  height: 14px;
  border-radius: 50%;
  background: #9aa7b4;
}
.webhooks-on {
  border-color: #9aa7b4;
  background: #9aa7b4;
}
.webhooks-on .webhooks-knob {
  margin-left: 16px;
  background: #0e1318;
}
.webhooks-locked {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  margin: 0;
  white-space: nowrap;
}
.webhooks-allow {
  display: flex;
  flex-direction: column;
  gap: 12px;
  padding: 16px;
  border-top: 1px solid #212b35;
}
.webhooks-chips {
  list-style: none;
  margin: 0;
  padding: 0;
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}
.webhooks-chip {
  display: inline-flex;
  align-items: center;
  min-height: 44px;
  box-sizing: border-box;
  padding: 0 12px;
  border-radius: 8px;
  background: #1c242d;
}
.webhooks-chip-x {
  padding-right: 0;
}
/* Its focus ring stays inside the chip, clear of the address. */
.webhooks-x {
  outline-offset: -2px;
}
.webhooks-none {
  display: flex;
  align-items: center;
  min-height: 44px;
}
.webhooks-add {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}
.webhooks-entry {
  flex: 1 1 200px;
  max-width: 320px;
  width: auto;
}
.webhooks-entry::placeholder {
  color: #9aa7b4;
  opacity: 1;
}
.webhooks-pad {
  padding: 0 16px 16px;
}
.webhooks-foot {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  min-height: 68px;
  box-sizing: border-box;
  padding: 12px 16px;
  border-top: 1px solid #212b35;
}

.webhooks-dialog {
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
}
.webhooks-dialog:modal {
  overscroll-behavior: contain;
}
.webhooks-dialog::backdrop {
  background: rgb(11 16 21 / 80%);
  overflow: hidden;
  overscroll-behavior: contain;
}
.webhooks-dialog-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 12px 12px 4px 24px;
}
.webhooks-dialog-title {
  margin: 0;
  font-size: 20px;
  line-height: 28px;
  font-weight: 600;
}
.webhooks-dialog-body {
  display: flex;
  flex-direction: column;
  gap: 16px;
  padding: 8px 24px 24px;
}
.webhooks-label {
  display: block;
  margin: 0 0 4px;
  color: #9aa7b4;
}
.webhooks-note {
  margin: 4px 0 0;
}
.webhooks-confirm {
  margin: 0;
  display: flex;
  flex-direction: column;
  gap: 4px;
  overflow-wrap: anywhere;
}
.webhooks-secret {
  margin: 0;
  box-sizing: border-box;
  padding: 12px;
  border: 1px solid #2c3742;
  border-radius: 8px;
  background: #0e1318;
  white-space: normal;
  overflow-wrap: anywhere;
  user-select: all;
}
.webhooks-shown {
  margin: 0;
  display: flex;
  align-items: center;
  gap: 6px;
  color: #f2b45c;
}
.webhooks-dialog-actions {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: flex-end;
  gap: 8px;
}
.webhooks-danger[class] {
  color: #ff8a80;
}
@media (max-width: 819px) {
  /* The bar's button drops its icon, as the S bar does. */
  .s-btn.webhooks-add-btn {
    padding: 0 12px;
  }
  .s-btn.webhooks-add-btn svg {
    display: none;
  }
  /* Rows take two lines: the URL over its status, the events beside both; the heads, the dates and the chevron go. */
  .webhooks-table {
    min-width: 0;
  }
  .webhooks-head,
  .webhooks-when,
  .webhooks-row > .s-chevron {
    display: none;
  }
  .webhooks-row.webhooks-grid {
    grid-template-columns: minmax(0, 1fr) auto;
    gap: 0 12px;
    padding: 4px 16px;
  }
  .webhooks-url {
    grid-area: 1 / 1;
  }
  .webhooks-st {
    grid-area: 2 / 1;
  }
  .webhooks-ev {
    grid-area: 1 / 2 / 3 / 3;
    justify-self: end;
  }
  .webhooks-dialog {
    margin-top: 56px;
    max-height: calc(100dvh - 72px);
  }
  .webhooks-dialog-head {
    padding-left: 16px;
  }
  .webhooks-dialog-body {
    padding: 8px 16px 16px;
  }
}
</style>
