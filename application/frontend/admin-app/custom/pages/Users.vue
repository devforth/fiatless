<template>
  <main class="console-page" :aria-busy="loading ? 'true' : 'false'">
    <PageHeader title="Users">
      <template v-if="mayRead && can(viewer, 'admin_users:create')" #actions>
        <button type="button" class="s-btn" aria-haspopup="dialog" @click="ask('invite')">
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
            <path d="M12 5v14M5 12h14" />
          </svg>
          Invite
        </button>
      </template>
    </PageHeader>
    <div class="console-stack">
      <p class="sr-only" role="status">{{ live }}</p>

      <section v-if="!mayRead" aria-labelledby="users-deny" class="users-deny">
        <svg
          width="20"
          height="20"
          viewBox="0 0 24 24"
          fill="none"
          stroke="#9AA7B4"
          stroke-width="2"
          stroke-linecap="round"
          stroke-linejoin="round"
          aria-hidden="true"
          class="flex-none"
        >
          <path d="M7 11V8a5 5 0 0 1 10 0v3M5 11h14v10H5z" />
        </svg>
        <h2 id="users-deny" class="users-deny-title">No access</h2>
        <p class="m-0 s-muted">Ask an admin for access</p>
      </section>

      <section v-else aria-label="Users" class="s-card">
        <div role="group" aria-label="Filters" class="users-filters">
          <label for="users-q" class="sr-only">Search users</label>
          <input
            id="users-q"
            v-model="search"
            class="s-field users-search"
            type="search"
            placeholder="Email"
            autocomplete="off"
            spellcheck="false"
          />
          <button v-if="search.trim()" type="button" class="users-text" @click="search = ''">Clear</button>
        </div>

        <div class="users-scroll">
          <div role="table" aria-label="Users" class="users-table">
            <div role="rowgroup">
              <div role="row" class="users-grid users-head">
                <span
                  v-for="head in HEADS"
                  :key="head.key"
                  role="columnheader"
                  :aria-sort="sort === head.key ? (up ? 'ascending' : 'descending') : undefined"
                >
                  <button type="button" class="users-th" @click="sortBy(head.key)">
                    <span>{{ head.label }}</span>
                    <svg
                      v-if="sort === head.key"
                      width="14"
                      height="14"
                      viewBox="0 0 24 24"
                      fill="none"
                      stroke="currentColor"
                      stroke-width="2"
                      stroke-linecap="round"
                      stroke-linejoin="round"
                      aria-hidden="true"
                      class="flex-none"
                    >
                      <path :d="up ? 'M12 19V5M6 11l6-6 6 6' : 'M12 5v14M6 13l6 6 6-6'" />
                    </svg>
                  </button>
                </span>
                <span aria-hidden="true"></span>
              </div>
            </div>
            <div role="rowgroup">
              <div v-for="user in pageRows" :key="user.id" role="row" class="users-grid users-row">
                <span role="rowheader" class="users-name">
                  <button type="button" class="users-go" aria-haspopup="dialog" @click="open(user)">
                    <span class="users-clip">{{ user.email }}</span>
                  </button>
                  <span v-if="isSelf(user)" class="users-chip">You</span>
                </span>
                <span role="cell" class="users-role">{{ titleOf(user) }}</span>
                <svg
                  width="16"
                  height="16"
                  viewBox="0 0 24 24"
                  fill="none"
                  stroke="#9AA7B4"
                  stroke-width="2"
                  stroke-linecap="round"
                  stroke-linejoin="round"
                  aria-hidden="true"
                  class="users-chev"
                >
                  <path d="M9.5 6l6 6-6 6" />
                </svg>
              </div>
            </div>
          </div>
        </div>

        <div v-if="error" role="alert" class="users-empty">
          <span class="s-bad">Users could not be read</span>
          <button type="button" class="s-btn" @click="reload">Try again</button>
        </div>
        <p v-else-if="loaded && !shown.length" role="status" class="users-none s-muted">No users found</p>
        <p v-else-if="!loaded" role="status" class="users-none s-muted">Loading…</p>

        <div v-if="shown.length" class="users-foot">
          <p role="status" class="m-0 s-muted s-num">{{ range }}</p>
          <div class="flex gap-2">
            <button
              type="button"
              class="s-btn users-page"
              aria-label="Previous page"
              :disabled="page === 0"
              @click="page--"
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
                <path d="M14.5 6l-6 6 6 6" />
              </svg>
            </button>
            <button
              type="button"
              class="s-btn users-page"
              aria-label="Next page"
              :disabled="(page + 1) * PAGE >= shown.length"
              @click="page++"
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
                <path d="M9.5 6l6 6-6 6" />
              </svg>
            </button>
          </div>
        </div>
      </section>
    </div>

    <Teleport to="body">
      <!-- The User dialog: a sheet on the right, below the plate. -->
      <dialog ref="sheet" class="users-sheet" aria-labelledby="users-sheet-h" closedby="any" @close="selected = null">
        <template v-if="selected">
          <div class="sheet-head">
            <h2 id="users-sheet-h" class="sheet-title">User</h2>
            <template v-if="acts.length">
              <button
                id="users-acts-trigger"
                ref="trigger"
                type="button"
                class="s-icon-btn sheet-icon"
                aria-haspopup="menu"
                :aria-expanded="actsOpen ? 'true' : 'false'"
                aria-label="More actions"
                commandfor="users-acts"
                command="toggle-popover"
                @pointerdown="pointerOpen = true"
                @keydown="triggerKey"
              >
                <svg width="20" height="20" viewBox="0 0 24 24" fill="currentColor" stroke="none" aria-hidden="true">
                  <circle cx="5" cy="12" r="1.7" />
                  <circle cx="12" cy="12" r="1.7" />
                  <circle cx="19" cy="12" r="1.7" />
                </svg>
              </button>
              <div id="users-acts" ref="menu" popover="auto" class="users-menu" @toggle="menuToggled">
                <div
                  focusgroup="menu nomemory"
                  :role="NATIVE_FOCUSGROUP ? undefined : 'menu'"
                  aria-labelledby="users-acts-trigger"
                  @keydown="menuKey"
                >
                  <button
                    v-for="act in acts"
                    :key="act.id"
                    type="button"
                    class="users-item"
                    :role="NATIVE_FOCUSGROUP ? undefined : 'menuitem'"
                    :aria-disabled="act.note ? 'true' : 'false'"
                    @click="pick(act)"
                  >
                    <span>{{ act.label }}</span><span class="s-muted">{{ act.note }}</span>
                  </button>
                </div>
              </div>
            </template>
            <button type="button" class="s-icon-btn sheet-icon" aria-label="Close user" @click="sheet?.close()">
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
                <path d="M6 6l12 12M18 6 6 18" />
              </svg>
            </button>
          </div>
          <p class="sheet-name">
            <span class="min-w-0"><span class="sr-only">Email: </span>{{ selected.email }}</span>
            <span v-if="isSelf(selected)" class="users-chip">You</span>
          </p>
          <dl class="sheet-facts">
            <div>
              <dt class="s-muted">Role</dt>
              <dd>
                <RouterLink
                  v-if="can(viewer, 'admin_roles:show') && roleKey(selected)"
                  :to="`/resource/admin_roles/show/${encodeURIComponent(roleKey(selected))}`"
                  class="s-link"
                >
                  {{ titleOf(selected) }}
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
                    <path d="M9.5 6l6 6-6 6" />
                  </svg>
                </RouterLink>
                <span v-else class="font-semibold">{{ titleOf(selected) }}</span>
              </dd>
            </div>
            <div v-if="sessions !== null">
              <dt class="s-muted">Sessions</dt>
              <dd :class="sessions ? 'font-semibold' : 's-muted'">{{ sessionsText(sessions) }}</dd>
            </div>
            <div v-if="grantsText(roleOf(selected), catalogKeys)">
              <dt class="s-muted">Permissions</dt>
              <dd class="font-semibold">{{ grantsText(roleOf(selected), catalogKeys) }}</dd>
            </div>
          </dl>
          <div class="sheet-more">
            <h3 class="m-0 sheet-h3">
              <button
                type="button"
                class="s-row sheet-more-row"
                :aria-expanded="more ? 'true' : 'false'"
                aria-controls="users-more"
                @click="more = !more"
              >
                <span>Details</span>
                <svg
                  width="16"
                  height="16"
                  viewBox="0 0 24 24"
                  fill="none"
                  stroke="#9AA7B4"
                  stroke-width="2"
                  stroke-linecap="round"
                  stroke-linejoin="round"
                  aria-hidden="true"
                  class="flex-none"
                >
                  <path :d="more ? 'M6 14.5l6-6 6 6' : 'M6 9.5l6 6 6-6'" />
                </svg>
              </button>
            </h3>
            <dl v-if="more" id="users-more" class="sheet-facts sheet-details">
              <div>
                <dt class="s-muted">Created</dt>
                <dd class="font-semibold">{{ formatConsoleDateTime(selected.created_at) || "—" }}</dd>
              </div>
              <div>
                <dt class="s-muted">Account ID</dt>
                <dd><CopyValue :value="selected.id" :shown="shortId(selected.id)" what="account ID" /></dd>
              </div>
            </dl>
          </div>
        </template>
      </dialog>

      <!-- Invite, Edit and the three confirmations. -->
      <dialog
        ref="form"
        class="users-dialog"
        aria-labelledby="users-form-h"
        @cancel="sending && $event.preventDefault()"
        @close="kind = null"
      >
        <template v-if="kind">
          <div class="dialog-head">
            <h2 id="users-form-h" class="dialog-title">{{ TITLES[kind] }}</h2>
            <button
              type="button"
              class="s-icon-btn sheet-icon"
              aria-label="Close"
              :disabled="sending"
              @click="form?.close()"
            >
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
                <path d="M6 6l12 12M18 6 6 18" />
              </svg>
            </button>
          </div>
          <form class="dialog-body" novalidate @submit.prevent="submit">
            <template v-if="kind === 'invite' || kind === 'edit'">
              <div>
                <label for="users-email" class="dialog-label">Email</label>
                <input
                  id="users-email"
                  v-model="draft.email"
                  class="s-field"
                  type="email"
                  autocomplete="off"
                  spellcheck="false"
                  autofocus
                />
              </div>
              <div>
                <label for="users-role" class="dialog-label">Role</label>
                <select
                  id="users-role"
                  v-model="draft.role"
                  class="s-field users-select"
                  :disabled="ownRole"
                  :aria-describedby="ownRole ? 'users-role-note' : undefined"
                >
                  <option v-for="option in roleOptions" :key="option.value" :value="option.value">
                    {{ option.label }}
                  </option>
                </select>
                <p v-if="ownRole" id="users-role-note" class="dialog-note s-muted">Your own role is fixed</p>
              </div>
              <div>
                <label for="users-pw" class="dialog-label">Password</label>
                <input
                  id="users-pw"
                  v-model="draft.password"
                  class="s-field"
                  type="password"
                  autocomplete="new-password"
                  :placeholder="kind === 'edit' ? 'Keep current' : ''"
                />
              </div>
            </template>
            <p v-else-if="kind !== 'delete'" class="dialog-line">
              <span class="font-semibold">{{ target?.email }}</span><span class="s-muted">{{ LINES[kind] }}</span>
            </p>
            <div v-else>
              <label for="users-typed" class="dialog-label"
                >Type <span class="dialog-typed">{{ target?.email }}</span></label
              >
              <input
                id="users-typed"
                v-model="draft.typed"
                class="s-field"
                type="email"
                autocomplete="off"
                spellcheck="false"
                autofocus
              />
            </div>
            <p v-if="failure" role="alert" class="dialog-error">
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
                <path d="M12 21a9 9 0 1 0 0-18 9 9 0 0 0 0 18zM9 9l6 6M15 9l-6 6" />
              </svg>
              <span>{{ failure }}</span>
            </p>
            <div class="dialog-actions">
              <button type="button" class="s-btn" :disabled="sending" @click="form?.close()">Cancel</button>
              <button
                type="submit"
                class="s-btn"
                :class="ready ? (kind === 'delete' ? 'users-danger' : 's-btn-primary') : 'users-wait'"
                :aria-disabled="ready && !sending ? 'false' : 'true'"
                :aria-busy="sending ? 'true' : 'false'"
              >
                {{ GO[kind] }}
              </button>
            </div>
          </form>
        </template>
      </dialog>
    </Teleport>
  </main>
</template>

<script setup lang="ts">
import { computed, nextTick, onMounted, ref, watch } from "vue";
import { useRoute } from "vue-router";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import { can } from "../shared/can";
import { formatConsoleDateTime } from "../shared/consoleDate";
import {
  grantsText,
  inviteRefusal,
  lastAdministrator,
  outranks,
  roleKey,
  roleTitle,
  sessionsText,
  shownAccounts,
  userActs,
  type Account,
  type RoleRow,
  type SortKey,
  type UserAct,
} from "../lib/users";
import CopyValue from "../components/CopyValue.vue";
import PageHeader from "../components/PageHeader.vue";

type Kind = "invite" | "edit" | "reset" | "end" | "delete";
const TITLES: Record<Kind, string> = {
  invite: "Invite user",
  edit: "Edit user",
  reset: "Reset 2FA?",
  end: "End sessions?",
  delete: "Delete user?",
};
const GO: Record<Kind, string> = {
  invite: "Invite",
  edit: "Save",
  reset: "Reset",
  end: "End sessions",
  delete: "Delete",
};
const LINES: Partial<Record<Kind, string>> = { reset: "Signs them out now", end: "Signs them out everywhere" };
const HEADS: { key: SortKey; label: string }[] = [
  { key: "email", label: "Email" },
  { key: "role", label: "Role" },
];
const PAGE = 25;
// Chromium 150 and later give a focusgroup its arrow keys and roles; elsewhere the menu supplies them.
const NATIVE_FOCUSGROUP = typeof HTMLElement !== "undefined" && "focusGroup" in HTMLElement.prototype;

const core = useCoreStore();
const route = useRoute();
const viewer = computed(() => core.adminUser);
const mayRead = computed(() => can(viewer.value, "admin_users:list"));

const users = ref<Account[]>([]);
const roles = ref<RoleRow[]>([]);
const loading = ref(false);
const loaded = ref(false);
const error = ref(false);
const live = ref("");
const search = ref("");
const sort = ref<SortKey>("email");
const up = ref(true);
const page = ref(0);

const catalogKeys = computed<string[]>(() => [
  ...new Set(
    ((route.meta.catalog ?? []) as { subjects: { cells: Record<string, { key: string } | null> }[] }[]).flatMap(
      (section) =>
        section.subjects.flatMap((subject) => Object.values(subject.cells).flatMap((cell) => (cell ? [cell.key] : []))),
    ),
  ),
]);
const roleOf = (user: { role: unknown }) => roles.value.find((role) => role.name === roleKey(user));
const titleOf = (user: { role: unknown }) => roleTitle(roleOf(user), roleKey(user));
const isSelf = (user: Account) =>
  String(user.id) === String((viewer.value as { dbUser?: { id?: unknown } } | null)?.dbUser?.id ?? "");
const shortId = (id: string) => (id.length <= 13 ? id : `${id.slice(0, 6)}…${id.slice(-6)}`);
const shown = computed(() =>
  shownAccounts(users.value, { q: search.value, sort: sort.value, up: up.value }, (name) =>
    roleTitle(
      roles.value.find((role) => role.name === name),
      name,
    ),
  ),
);
const pageRows = computed(() => shown.value.slice(page.value * PAGE, (page.value + 1) * PAGE));
const range = computed(
  () => `${page.value * PAGE + 1}–${Math.min((page.value + 1) * PAGE, shown.value.length)} of ${shown.value.length}`,
);
watch(search, () => {
  page.value = 0;
});

function sortBy(key: SortKey) {
  up.value = sort.value === key ? !up.value : true;
  sort.value = key;
  page.value = 0;
}

async function readAll(resourceId: string, field: string) {
  const rows: any[] = [];
  for (let offset = 0; ; offset += 100) {
    const answer = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: { source: "list", resourceId, limit: 100, offset, filters: [], sort: [{ field, direction: "asc" }] },
    });
    if (!answer || answer.error || !Array.isArray(answer.data))
      throw new Error(answer?.error || `${resourceId} unreadable`);
    rows.push(...answer.data);
    if (answer.data.length < 100) return rows;
  }
}
async function reload() {
  if (!mayRead.value) return;
  loading.value = true;
  try {
    const [accounts, roleRows] = await Promise.allSettled([
      readAll("admin_users", "email"),
      can(viewer.value, "admin_roles:list") ? readAll("admin_roles", "name") : Promise.resolve([]),
    ]);
    if (accounts.status === "rejected") throw accounts.reason;
    users.value = accounts.value.map((row: any) => ({ ...row, id: String(row.id) }));
    // Without the role grants, roles read by their keys and no account is marked the last administrator.
    roles.value = roleRows.status === "fulfilled" ? roleRows.value : [];
    error.value = false;
    page.value = Math.min(page.value, Math.max(0, Math.ceil(shown.value.length / PAGE) - 1));
  } catch {
    error.value = true;
  } finally {
    loading.value = false;
    loaded.value = true;
  }
}

// The User dialog.
const sheet = ref<HTMLDialogElement | null>(null);
const selected = ref<Account | null>(null);
const sessions = ref<number | null>(null);
const more = ref(false);
async function open(user: Account) {
  selected.value = user;
  sessions.value = null;
  more.value = false;
  await nextTick();
  if (sheet.value && !sheet.value.open) sheet.value.showModal();
  // Another account's sessions need custom:sessions.manage; the plugin answers allowed: false without it.
  const answer = await callAdminForthApi({
    path: "/plugin/user-sessions/list",
    method: "POST",
    body: { userPk: user.id },
    silentError: true,
  }).catch(() => null);
  if (selected.value?.id === user.id && answer?.allowed && Array.isArray(answer.sessions))
    sessions.value = answer.sessions.length;
}
const acts = computed<UserAct[]>(() => {
  const user = selected.value;
  if (!user) return [];
  const self = isSelf(user);
  // Your own count includes this session.
  const others = sessions.value === null ? null : Math.max(0, sessions.value - (self ? 1 : 0));
  return userActs(viewer.value, {
    self,
    outranked: outranks(viewer.value, roleOf(user)),
    lastAdmin: lastAdministrator(user, users.value, roleOf),
    otherSessions: others,
  });
});

// More actions: a popover menu. A keyboard open enters it; a pointer open leaves focus on the trigger.
const trigger = ref<HTMLButtonElement | null>(null);
const menu = ref<HTMLElement | null>(null);
const actsOpen = ref(false);
let pointerOpen = false;
const items = () =>
  [...(menu.value?.querySelectorAll<HTMLButtonElement>("button") ?? [])].filter(
    (item) => item.getAttribute("aria-disabled") !== "true",
  );
function menuToggled(event: Event) {
  actsOpen.value = (event as ToggleEvent).newState === "open";
  if (actsOpen.value && !pointerOpen) items()[0]?.focus();
  pointerOpen = false;
}
function triggerKey(event: KeyboardEvent) {
  if (event.key !== "ArrowDown") return;
  event.preventDefault();
  if (!actsOpen.value) menu.value?.showPopover({ source: trigger.value ?? undefined } as never);
  else items()[0]?.focus();
}
function menuKey(event: KeyboardEvent) {
  if (NATIVE_FOCUSGROUP || !["ArrowDown", "ArrowUp", "Home", "End"].includes(event.key)) return;
  const list = items();
  const at = list.indexOf(document.activeElement as HTMLButtonElement);
  if (at < 0) return;
  event.preventDefault();
  const next =
    event.key === "Home"
      ? 0
      : event.key === "End"
        ? list.length - 1
        : (at + (event.key === "ArrowUp" ? -1 : 1) + list.length) % list.length;
  list[next].focus();
}
function pick(act: UserAct) {
  if (act.note) return;
  menu.value?.hidePopover();
  void ask(act.id, selected.value);
}

// The form dialog. Every write goes through the resource or plugin route the record pages use, with its hooks and audit.
const form = ref<HTMLDialogElement | null>(null);
const kind = ref<Kind | null>(null);
const target = ref<Account | null>(null);
const draft = ref({ email: "", role: "", password: "", typed: "" });
const failure = ref("");
const sending = ref(false);
const roleOptions = ref<{ value: string; label: string }[]>([]);
const ownRole = computed(() => kind.value === "edit" && !!target.value && isSelf(target.value));
const ready = computed(
  () => kind.value !== "delete" || draft.value.typed.trim().toLowerCase() === target.value?.email.toLowerCase(),
);

async function ask(next: Kind, user: Account | null = null) {
  kind.value = next;
  target.value = user;
  failure.value = "";
  draft.value = { email: user?.email ?? "", role: user ? roleKey(user) : "", password: "", typed: "" };
  if (next === "invite" || next === "edit") void loadRoleOptions(next === "invite");
  await nextTick();
  if (form.value && !form.value.open) form.value.showModal();
}
// The options AdminForth's own create page offers (its foreign-key list), labelled by name; least privilege first.
async function loadRoleOptions(pickDefault: boolean) {
  const answer = await callAdminForthApi({
    path: "/get_resource_foreign_data",
    method: "POST",
    body: { resourceId: "admin_users", column: "role", limit: 100, offset: 0 },
  });
  const items = Array.isArray(answer?.items) ? answer.items : [];
  roleOptions.value = items.map((item: { value: unknown; label: unknown }) => ({
    value: String(item.value),
    label: roleTitle({ name: String(item.value), label: item.label }, String(item.value)),
  }));
  if (pickDefault && !draft.value.role)
    draft.value.role =
      roleOptions.value.find((option) => option.value === "observer")?.value ?? roleOptions.value[0]?.value ?? "";
}

let resetActionId = "";
async function resetAction(): Promise<string> {
  if (resetActionId) return resetActionId;
  const answer = await callAdminForthApi({
    path: "/get_resource",
    method: "POST",
    body: { resourceId: "admin_users" },
  });
  const action = (answer?.resource?.options?.actions ?? []).find(
    (entry: { name?: string }) => entry.name === "Reset two-factor",
  );
  resetActionId = String(action?.id ?? "");
  return resetActionId;
}

// Answers the refusal to show, or "" once done.
async function send(): Promise<string> {
  const user = target.value;
  const { email, role, password } = draft.value;
  if (kind.value === "invite" || kind.value === "edit") {
    const refusal = inviteRefusal({ email, password }, kind.value === "edit");
    if (refusal) return refusal;
  }
  if (kind.value === "invite") {
    if (!role) return "Choose a role";
    const answer = await callAdminForthApi({
      path: "/create_record",
      method: "POST",
      body: { resourceId: "admin_users", record: { email: email.trim(), role, password } },
    });
    return answer?.ok ? "" : String(answer?.error || "The user was not invited");
  }
  if (!user) return "No such account";
  if (kind.value === "edit") {
    const record: Record<string, string> = {};
    if (email.trim() !== user.email) record.email = email.trim();
    if (!ownRole.value && role && role !== roleKey(user)) record.role = role;
    if (password) record.password = password;
    if (!Object.keys(record).length) return "";
    const answer = await callAdminForthApi({
      path: "/update_record",
      method: "POST",
      body: { resourceId: "admin_users", recordId: user.id, record },
    });
    return answer?.ok ? "" : String(answer?.error || "Not saved");
  }
  if (kind.value === "reset") {
    const actionId = await resetAction();
    if (!actionId) return "Reset is not available";
    const answer = await callAdminForthApi({
      path: "/start_custom_action",
      method: "POST",
      body: { resourceId: "admin_users", actionId, recordId: user.id },
    });
    return answer?.ok ? "" : String(answer?.error || "2FA was not reset");
  }
  if (kind.value === "end") {
    const answer = await callAdminForthApi({
      path: "/plugin/user-sessions/revoke-others",
      method: "POST",
      body: { userPk: user.id },
    });
    return answer?.ok ? "" : String(answer?.error || "Sessions were not ended");
  }
  const answer = await callAdminForthApi({
    path: "/delete_record",
    method: "POST",
    body: { resourceId: "admin_users", primaryKey: user.id },
  });
  return answer?.ok ? "" : String(answer?.error || "The user was not deleted");
}

const DONE: Record<Kind, (email: string) => string> = {
  invite: (email) => `${email} invited.`,
  edit: () => "Saved.",
  reset: () => "Two-factor reset.",
  end: () => "Sessions ended.",
  delete: (email) => `${email} deleted.`,
};
async function submit() {
  if (!kind.value || !ready.value || sending.value) return;
  sending.value = true;
  failure.value = "";
  const done = kind.value;
  const email = done === "invite" ? draft.value.email.trim() : (target.value?.email ?? "");
  try {
    failure.value = await send();
  } catch {
    failure.value = "Not done. Try again.";
  }
  sending.value = false;
  if (failure.value) return;
  form.value?.close();
  live.value = DONE[done](email);
  if (done === "delete") sheet.value?.close();
  await reload();
  // The open User dialog follows the account it shows.
  if (selected.value) {
    const fresh = users.value.find((user) => user.id === selected.value?.id);
    if (fresh) void open(fresh);
  }
}

// /resource/admin_users?user=<id or email>, from the audit log, opens that account.
async function openFromRoute() {
  const wanted = typeof route.query.user === "string" ? route.query.user : "";
  const user = wanted && users.value.find((entry) => entry.id === wanted || entry.email === wanted);
  if (user) await open(user);
}

onMounted(async () => {
  await reload();
  await openFromRoute();
});
</script>

<style scoped>
.users-deny {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 12px;
  min-height: 72px;
  box-sizing: border-box;
  padding: 12px 16px;
  border-radius: 10px;
  background: #151c23;
}
.users-deny-title {
  margin: 0;
  font-size: 14px;
  line-height: 20px;
  font-weight: 600;
}
.users-filters {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
  padding: 12px 16px;
}
.s-field.users-search {
  flex: 1 1 180px;
  width: auto;
  max-width: 240px;
}
.users-search::placeholder {
  color: #9aa7b4;
  opacity: 1;
}
.users-text {
  display: inline-flex;
  align-items: center;
  justify-content: center;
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
.users-text:hover {
  text-decoration: underline;
}

.users-scroll {
  overflow-x: auto;
}
.users-table {
  min-width: 560px;
}
.users-grid {
  display: grid;
  grid-template-columns: minmax(0, 1.6fr) minmax(0, 1fr) 16px;
  align-items: center;
  gap: 16px;
}
.users-head {
  min-height: 44px;
  padding: 0 16px;
  color: #9aa7b4;
}
.users-th {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  min-width: 44px;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: #9aa7b4;
  font: inherit;
  white-space: nowrap;
  cursor: pointer;
}
.users-th:hover {
  color: #e9eef4;
}
.users-th:focus-visible {
  outline-offset: -2px;
}
.users-row {
  position: relative;
  min-height: 52px;
  padding: 0 16px;
  box-sizing: border-box;
  border-top: 1px solid #212b35;
}
.users-row:hover {
  background: #1c242d;
}
.users-name {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}
.users-clip {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
/* The email is the row's button; its click area is the whole row. */
.users-go {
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
.users-go::after {
  content: "";
  position: absolute;
  inset: 0;
}
.users-chip {
  display: inline-flex;
  align-items: center;
  flex: none;
  min-height: 24px;
  padding: 0 8px;
  border-radius: 8px;
  background: #1c242d;
  color: #9aa7b4;
}
.users-role {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.users-chev {
  justify-self: end;
}
.users-none {
  margin: 0;
  padding: 24px 16px;
  border-top: 1px solid #212b35;
  text-align: center;
}
.users-empty {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px 16px;
  min-height: 72px;
  box-sizing: border-box;
  padding: 12px 16px;
  border-top: 1px solid #212b35;
  font-weight: 600;
}
.users-foot {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px 16px;
  padding: 8px 16px;
  border-top: 1px solid #212b35;
}
.s-btn.users-page {
  width: 44px;
  padding: 0;
}
.s-btn.users-page:disabled {
  color: #6b7785;
  opacity: 1;
}

.users-sheet {
  position: fixed;
  inset: var(--console-plate, 0px) 0 0 auto;
  width: min(520px, 100vw);
  max-width: 100vw;
  height: auto;
  max-height: none;
  margin: 0;
  padding: 0;
  box-sizing: border-box;
  overflow-y: auto;
  border: 0;
  border-left: 1px solid #212b35;
  background: #151c23;
  color: #e9eef4;
  font-size: 14px;
  line-height: 20px;
  overscroll-behavior: contain;
}
.users-sheet::backdrop,
.users-dialog::backdrop {
  inset: var(--console-plate, 0px) 0 0 0;
  background: rgb(11 16 21 / 72%);
  overflow: hidden;
  overscroll-behavior: contain;
}
.sheet-head {
  position: relative;
  display: flex;
  align-items: center;
  gap: 8px;
  height: 56px;
  box-sizing: border-box;
  padding: 0 8px 0 24px;
  border-bottom: 1px solid #212b35;
}
.sheet-title {
  flex: 1 1 auto;
  min-width: 0;
  margin: 0;
  font-size: 14px;
  line-height: 20px;
  font-weight: 600;
}
.sheet-icon:hover {
  color: #e9eef4;
}
.sheet-name {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px 8px;
  margin: 0;
  padding: 24px;
  font-size: 20px;
  line-height: 28px;
  font-weight: 600;
  overflow-wrap: anywhere;
}
.sheet-facts {
  margin: 0;
  padding: 0 24px;
}
.sheet-facts > div {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 16px;
  min-height: 44px;
  border-top: 1px solid #212b35;
}
.sheet-facts dd {
  margin: 0;
  min-width: 0;
  display: flex;
  justify-content: flex-end;
  text-align: right;
  overflow-wrap: anywhere;
  font-variant-numeric: tabular-nums;
}
.sheet-more {
  margin-top: 8px;
  border-top: 1px solid #212b35;
}
.sheet-h3 {
  font-size: 14px;
  line-height: 20px;
}
.s-row.sheet-more-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 0 24px;
  font-weight: 600;
}
.sheet-details {
  padding-bottom: 16px;
}

/* More actions: anchored under its trigger, right edges aligned. */
.users-menu {
  position-area: block-end span-inline-start;
  position-try-fallbacks: flip-block;
  inset: auto;
  margin: 4px 0 0;
  min-width: 220px;
  padding: 4px;
  box-sizing: border-box;
  border: 1px solid #2c3742;
  border-radius: 8px;
  background: #1c242d;
  color: #e9eef4;
}
.users-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  width: 100%;
  min-height: 44px;
  padding: 0 12px;
  box-sizing: border-box;
  border: 0;
  border-radius: 8px;
  background: transparent;
  color: #e9eef4;
  font: inherit;
  text-align: left;
  white-space: nowrap;
  cursor: pointer;
}
.users-item[aria-disabled="true"] {
  color: #9aa7b4;
  cursor: default;
}
.users-item:not([aria-disabled="true"]):hover {
  background: #2c3742;
}
.users-item:focus-visible {
  outline-offset: -2px;
}

.users-dialog {
  width: min(480px, calc(100vw - 32px));
  max-height: calc(100dvh - 112px);
  overflow-y: auto;
  box-sizing: border-box;
  margin: calc(var(--console-plate, 0px) + 88px) auto auto;
  padding: 0;
  border: 1px solid #2c3742;
  border-radius: 10px;
  background: #151c23;
  color: #e9eef4;
  font-size: 14px;
  line-height: 20px;
  overscroll-behavior: contain;
}
.dialog-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  padding: 12px 12px 4px 24px;
}
.dialog-title {
  margin: 0;
  font-size: 20px;
  line-height: 28px;
  font-weight: 600;
}
.dialog-body {
  display: flex;
  flex-direction: column;
  gap: 16px;
  padding: 8px 24px 24px;
}
.dialog-label {
  display: block;
  margin: 0 0 4px;
  color: #9aa7b4;
}
.dialog-typed {
  color: #e9eef4;
  overflow-wrap: anywhere;
}
.dialog-note {
  margin: 4px 0 0;
}
.users-select {
  cursor: pointer;
  color-scheme: dark;
}
.users-select:disabled {
  border-color: #2c3742;
  background: #151c23;
  color: #9aa7b4;
  cursor: default;
}
.dialog-line {
  display: flex;
  flex-wrap: wrap;
  gap: 0 8px;
  margin: 0;
}
.dialog-error {
  display: flex;
  align-items: center;
  gap: 6px;
  margin: 0;
  color: #ff8a80;
}
.dialog-actions {
  display: flex;
  flex-wrap: wrap;
  justify-content: flex-end;
  gap: 8px;
}
/* A button that waits for its field reads as muted, not as an action. */
.users-wait[class] {
  color: #9aa7b4;
  cursor: default;
}
.users-wait:hover {
  background: #1c242d;
}
.users-danger[class] {
  color: #ff8a80;
}

@media (max-width: 819px) {
  .s-field.users-search {
    flex: 1 1 100%;
    max-width: none;
  }
  .users-table {
    min-width: 0;
  }
  .users-head,
  .users-chev {
    display: none;
  }
  /* A long role name truncates rather than crushing the email. */
  .users-row.users-grid {
    grid-template-columns: minmax(0, 1fr) fit-content(45%);
    gap: 0 12px;
    padding: 4px 16px;
  }
  .sheet-head {
    padding-left: 16px;
  }
  .sheet-name,
  .sheet-facts,
  .s-row.sheet-more-row {
    padding-left: 16px;
    padding-right: 16px;
  }
  .users-dialog {
    margin-top: calc(var(--console-plate, 0px) + 72px);
    max-height: calc(100dvh - 104px);
  }
  .dialog-head {
    padding-left: 16px;
  }
  .dialog-body {
    padding: 8px 16px 16px;
  }
}
</style>
