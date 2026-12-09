<template>
  <main class="console-page" :aria-busy="loading ? 'true' : 'false'">
    <PageHeader title="Roles">
      <template v-if="mayRead && can(viewer, 'admin_roles:create')" #actions>
        <button type="button" class="s-btn" aria-haspopup="dialog" @click="ask('new')">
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
          New role
        </button>
      </template>
    </PageHeader>
    <div class="console-stack">
      <p class="sr-only" role="status">{{ live }}</p>

      <section v-if="!mayRead" aria-labelledby="roles-deny" class="roles-deny">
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
        <h2 id="roles-deny" class="roles-deny-title">No access</h2>
        <p class="m-0 s-muted">Ask an admin for access</p>
      </section>

      <section v-else aria-label="Roles" class="s-card roles-card">
        <div class="roles-head">
          <Segmented
            v-model="tab"
            label="Menu section"
            :options="sections.map((entry) => ({ id: entry.id, label: entry.label }))"
            @update:model-value="open = null"
          />
          <p class="roles-legend">
            <svg
              width="16"
              height="16"
              viewBox="0 0 24 24"
              fill="none"
              stroke="#F2B45C"
              stroke-width="2"
              stroke-linecap="round"
              stroke-linejoin="round"
              aria-hidden="true"
              class="flex-none"
            >
              <path :d="WARNING" />
            </svg>
            High risk
          </p>
        </div>

        <div v-if="changes > 0 || failure" class="roles-bar">
          <p class="roles-bar-text">
            <svg
              width="20"
              height="20"
              viewBox="0 0 24 24"
              fill="none"
              stroke="#F2B45C"
              stroke-width="2"
              stroke-linecap="round"
              stroke-linejoin="round"
              aria-hidden="true"
              class="flex-none"
            >
              <path :d="WARNING" />
            </svg>
            <span class="roles-bar-words">
              <span class="font-semibold">Not saved</span>
              <span v-if="changes > 0" class="s-warn s-num"
                >{{ changes }} {{ changes === 1 ? "change" : "changes" }}</span
              >
              <span v-if="failure" role="alert" class="s-bad">{{ failure }}</span>
            </span>
          </p>
          <button type="button" class="s-btn" :disabled="saving" @click="discard">Discard</button>
          <button
            type="button"
            class="s-btn s-btn-primary"
            :disabled="saving || changes === 0"
            :aria-busy="saving ? 'true' : 'false'"
            @click="save"
          >
            Save
          </button>
        </div>

        <div v-if="columns.length" class="roles-picker">
          <Segmented
            :model-value="pickedName"
            label="Role"
            :options="columns.map((column) => ({ id: column.name, label: column.title }))"
            @update:model-value="picked = $event"
          />
        </div>

        <div v-if="error" role="alert" class="roles-empty">
          <span class="s-bad">Roles could not be read</span>
          <button type="button" class="s-btn" @click="reload()">Try again</button>
        </div>
        <p v-else-if="!loaded" role="status" class="roles-none s-muted">Loading…</p>

        <div v-else class="roles-scroll">
          <div role="table" aria-label="Roles" class="roles-table" :style="{ '--roles-cols': columns.length }">
            <div role="rowgroup">
              <div role="row" class="roles-grid roles-headrow">
                <span role="columnheader"><span class="sr-only">Permission</span></span>
                <div
                  v-for="column in columns"
                  :key="column.name"
                  role="columnheader"
                  class="roles-th-cell"
                  :class="shownOn(column)"
                >
                  <button
                    :id="`roles-th-${column.name}`"
                    type="button"
                    class="roles-th"
                    aria-haspopup="menu"
                    :aria-expanded="menuOpen === menuId(column.name) ? 'true' : 'false'"
                    :commandfor="menuId(column.name)"
                    command="toggle-popover"
                    @pointerdown="pointerOpen = true"
                    @keydown="triggerKey(column.name, $event)"
                  >
                    <span>{{ column.title }}</span>
                    <svg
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
                      <path d="M6 9.5l6 6 6-6" />
                    </svg>
                  </button>
                  <div
                    :id="menuId(column.name)"
                    popover="auto"
                    class="roles-pop"
                    @toggle="menuToggled(column.name, $event)"
                  >
                    <p class="roles-pop-note">{{ column.note }}</p>
                    <p class="roles-pop-line">
                      <span>High risk</span><strong>{{ column.counts(heldOf(column)).risky }}</strong>
                    </p>
                    <template v-if="column.strays.length">
                      <p class="roles-pop-line">
                        <span>Grants nothing</span><strong>{{ column.strays.length }}</strong>
                      </p>
                      <p class="roles-pop-keys">{{ column.strays.join(", ") }}</p>
                    </template>
                    <div
                      v-if="actsOf(column).length"
                      focusgroup="menu nomemory"
                      :role="NATIVE_FOCUSGROUP ? undefined : 'menu'"
                      :aria-label="`${column.title} actions`"
                      @keydown="menuKey"
                    >
                      <button
                        v-for="act in actsOf(column)"
                        :key="act.id"
                        type="button"
                        class="roles-item"
                        :role="NATIVE_FOCUSGROUP ? undefined : 'menuitem'"
                        :aria-disabled="act.note ? 'true' : 'false'"
                        @click="pick(column, act)"
                      >
                        <span>{{ act.label }}</span><span class="s-muted">{{ act.note }}</span>
                      </button>
                    </div>
                  </div>
                  <span class="roles-count"
                    ><span class="sr-only">Granted: </span
                    ><span class="roles-count-n">{{ column.counts(heldOf(column)).count }}</span>
                    {{ column.counts(heldOf(column)).total }}</span
                  >
                </div>
                <span aria-hidden="true"></span>
              </div>
            </div>
            <div role="rowgroup">
              <template v-for="row in section?.rows ?? []" :key="row.id">
                <div role="row" class="roles-grid roles-row">
                  <div role="rowheader" class="roles-name">
                    <button
                      type="button"
                      class="roles-go"
                      :aria-expanded="open === row.id ? 'true' : 'false'"
                      @click="open = open === row.id ? null : row.id"
                    >
                      <span class="min-w-0">{{ row.label }}</span>
                      <template v-if="row.risk">
                        <svg
                          width="16"
                          height="16"
                          viewBox="0 0 24 24"
                          fill="none"
                          stroke="#F2B45C"
                          stroke-width="2"
                          stroke-linecap="round"
                          stroke-linejoin="round"
                          aria-hidden="true"
                          class="flex-none"
                        >
                          <path :d="WARNING" />
                        </svg>
                        <span class="sr-only">, high risk</span>
                      </template>
                    </button>
                  </div>
                  <div
                    v-for="column in columns"
                    :key="column.name"
                    role="cell"
                    class="roles-cell"
                    :class="shownOn(column)"
                  >
                    <button
                      type="button"
                      role="checkbox"
                      class="roles-switch"
                      :aria-checked="checked(column, row.keys)"
                      :aria-label="switchLabel(column, row.keys, row.label)"
                      :aria-disabled="locked(column) ? 'true' : undefined"
                      @click="flip(column, row.keys)"
                    >
                      <span aria-hidden="true" class="roles-track" :data-state="switchOf(heldOf(column), row.keys)"
                        ><span class="roles-knob"></span
                      ></span>
                      <span v-if="changed(column, row.keys)" aria-hidden="true" class="roles-dot"></span>
                    </button>
                  </div>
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
                    class="roles-chev"
                  >
                    <path :d="open === row.id ? 'M6 14.5l6-6 6 6' : 'M6 9.5l6 6 6-6'" />
                  </svg>
                </div>
                <template v-if="open === row.id">
                  <template v-if="row.subs.length > 1">
                    <div v-for="sub in row.subs" :key="sub.key" role="row" class="roles-grid roles-subrow">
                      <div role="rowheader" class="roles-subname">
                        <span class="whitespace-nowrap">{{ sub.label }}</span>
                        <template v-if="sub.risk">
                          <svg
                            width="16"
                            height="16"
                            viewBox="0 0 24 24"
                            fill="none"
                            stroke="#F2B45C"
                            stroke-width="2"
                            stroke-linecap="round"
                            stroke-linejoin="round"
                            aria-hidden="true"
                            class="flex-none"
                          >
                            <path :d="WARNING" />
                          </svg>
                          <span class="sr-only">High risk</span>
                        </template>
                      </div>
                      <div
                        v-for="column in columns"
                        :key="column.name"
                        role="cell"
                        class="roles-cell"
                        :class="shownOn(column)"
                      >
                        <button
                          type="button"
                          role="checkbox"
                          class="roles-switch"
                          :aria-checked="checked(column, [sub.key])"
                          :aria-label="switchLabel(column, [sub.key], `${row.label}, ${sub.label}`)"
                          :aria-disabled="locked(column) ? 'true' : undefined"
                          @click="flip(column, [sub.key])"
                        >
                          <span aria-hidden="true" class="roles-track" :data-state="switchOf(heldOf(column), [sub.key])"
                            ><span class="roles-knob"></span
                          ></span>
                          <span v-if="changed(column, [sub.key])" aria-hidden="true" class="roles-dot"></span>
                        </button>
                      </div>
                      <span aria-hidden="true"></span>
                    </div>
                  </template>
                  <div v-else-if="row.desc" role="row" class="roles-grid">
                    <div role="cell" class="roles-note">{{ row.desc }}</div>
                  </div>
                </template>
              </template>
            </div>
          </div>
        </div>
      </section>
    </div>

    <Teleport to="body">
      <!-- New role, Edit role and Delete role. Every write goes through admin_roles' own routes, hooks and audit. -->
      <dialog
        ref="form"
        class="roles-dialog"
        aria-labelledby="roles-form-h"
        @cancel="sending && $event.preventDefault()"
        @close="kind = null"
      >
        <template v-if="kind">
          <div class="dialog-head">
            <h2 id="roles-form-h" class="dialog-title">{{ TITLES[kind] }}</h2>
            <button
              type="button"
              class="s-icon-btn dialog-icon"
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
            <template v-if="kind !== 'delete'">
              <div>
                <label for="roles-name" class="dialog-label">Name</label>
                <input
                  id="roles-name"
                  v-model="draft.name"
                  class="s-field"
                  :class="{ 'roles-off': kind === 'edit' }"
                  type="text"
                  autocomplete="off"
                  spellcheck="false"
                  placeholder="support_lead"
                  :disabled="kind === 'edit'"
                  aria-describedby="roles-name-note"
                />
                <p id="roles-name-note" class="dialog-note s-muted">
                  {{ kind === "new" ? "Cannot change later" : "" }}
                </p>
              </div>
              <div>
                <label for="roles-desc" class="dialog-label">Description</label>
                <input id="roles-desc" v-model="draft.desc" class="s-field" type="text" autocomplete="off" />
              </div>
              <div v-if="kind === 'new' && !draft.copy">
                <label for="roles-base" class="dialog-label">Based on</label>
                <select id="roles-base" v-model="draft.based" class="s-field roles-select">
                  <option value="">Nothing</option>
                  <option v-for="column in columns" :key="column.name" :value="column.name">{{ column.title }}</option>
                </select>
              </div>
              <div v-else-if="kind === 'new'">
                <label for="roles-from" class="dialog-label">Based on</label>
                <input
                  id="roles-from"
                  class="s-field roles-off"
                  type="text"
                  :value="columns.find((column) => column.name === draft.based)?.title ?? ''"
                  disabled
                />
              </div>
            </template>
            <p v-else class="dialog-line">
              <span class="font-semibold">{{ target?.title }}</span>
              <span v-if="holders" class="s-muted">No user holds it</span>
            </p>
            <p v-if="refusal" role="alert" class="dialog-error">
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
              <span>{{ refusal }}</span>
            </p>
            <div class="dialog-actions">
              <button type="button" class="s-btn" :disabled="sending" @click="form?.close()">Cancel</button>
              <button
                type="submit"
                class="s-btn"
                :class="kind === 'delete' ? 'roles-danger' : 's-btn-primary'"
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
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from "vue";
import { onBeforeRouteLeave, useRoute } from "vue-router";
import { useAdminforth } from "@/adminforth";
import { useCoreStore } from "@/stores/core";
import { callAdminForthApi } from "@/utils";
import { can } from "../shared/can";
import {
  catalogRisks,
  changesOf,
  flipped,
  labelFor,
  matrixOf,
  nameRefusal,
  roleActs,
  roleColumn,
  roleOrder,
  savedGrants,
  saveEach,
  switchOf,
  type CatalogSection,
  type RoleAct,
  type RoleColumn,
  type RoleRow,
} from "../lib/rolePermissions";
import { roleKey } from "../lib/users";
import PageHeader from "../components/PageHeader.vue";
import Segmented from "../components/Segmented.vue";

type Kind = "new" | "edit" | "delete";
const TITLES: Record<Kind, string> = { new: "New role", edit: "Edit role", delete: "Delete role?" };
const GO: Record<Kind, string> = { new: "Create", edit: "Save", delete: "Delete" };
const WARNING = "M12 3.8 2.8 19.5h18.4zM12 9.8v4.6M12 17v.2";
// Chromium 150 and later give a focusgroup its arrow keys and roles; elsewhere the menu supplies them.
const NATIVE_FOCUSGROUP = typeof HTMLElement !== "undefined" && "focusGroup" in HTMLElement.prototype;

const core = useCoreStore();
const route = useRoute();
const { confirm } = useAdminforth();
const viewer = computed(() => core.adminUser);
const mayRead = computed(() => can(viewer.value, "admin_roles:list"));

// The grid's shape is the catalog index.ts hands the page; a role holds only what it names.
const catalog = computed<CatalogSection[]>(
  () => (Array.isArray(route.meta.catalog) ? route.meta.catalog : []) as CatalogSection[],
);
const sections = computed(() => matrixOf(catalog.value));
const risks = computed(() => catalogRisks(catalog.value));
const catalogKeys = computed(() => [...risks.value.keys()]);
const risky = computed(() => new Set([...risks.value].filter(([, risk]) => risk === "high").map(([key]) => key)));

const rows = ref<RoleRow[]>([]);
const holders = ref<Map<string, number> | null>(null);
const held = ref<Record<string, Set<string>>>({});
const loading = ref(false);
const loaded = ref(false);
const error = ref(false);
const live = ref("");
const failure = ref("");
const saving = ref(false);
const tab = ref("merchant");
const open = ref<string | null>(null);
const picked = ref("");

const columns = computed(() => rows.value.map((row) => roleColumn(row, catalogKeys.value, risky.value)));
const section = computed(() => sections.value.find((entry) => entry.id === tab.value) ?? sections.value[0]);
const heldOf = (column: RoleColumn) => held.value[column.name] ?? column.base;
const changes = computed(() =>
  columns.value.reduce((sum, column) => sum + changesOf(column.base, heldOf(column)).length, 0),
);
const locked = (column: RoleColumn) => column.wildcard || saving.value || !can(viewer.value, "admin_roles:edit");
// A phone shows one role's column at a time; a pick whose role is gone falls back to the first.
const pickedName = computed(() =>
  columns.value.some((column) => column.name === picked.value) ? picked.value : (columns.value[0]?.name ?? ""),
);
const shownOn = (column: RoleColumn) => ["roles-c", { "roles-con": column.name === pickedName.value }];
const checked = (column: RoleColumn, keys: readonly string[]) => {
  const state = switchOf(heldOf(column), keys);
  return state === "on" ? "true" : state === "off" ? "false" : "mixed";
};
const changed = (column: RoleColumn, keys: readonly string[]) =>
  keys.some((key) => column.base.has(key) !== heldOf(column).has(key));
const switchLabel = (column: RoleColumn, keys: readonly string[], what: string) =>
  `${column.title}: ${what}${changed(column, keys) ? ", changed" : ""}`;
const actsOf = (column: RoleColumn) =>
  roleActs(
    viewer.value,
    { wildcard: column.wildcard, holders: holders.value?.get(column.name) ?? null },
    section.value?.label ?? "",
  );

function flip(column: RoleColumn, keys: readonly string[]) {
  if (locked(column)) return;
  held.value = { ...held.value, [column.name]: flipped(heldOf(column), keys, switchOf(heldOf(column), keys) !== "on") };
}

async function readAll(resourceId: string, field: string) {
  const all: any[] = [];
  for (let offset = 0; ; offset += 100) {
    const answer = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: { source: "list", resourceId, limit: 100, offset, filters: [], sort: [{ field, direction: "asc" }] },
    });
    if (!answer || answer.error || !Array.isArray(answer.data))
      throw new Error(answer?.error || `${resourceId} unreadable`);
    all.push(...answer.data);
    if (answer.data.length < 100) return all;
  }
}

// keep: this page's state for roles whose changes are still unsaved; every other role takes what is stored.
async function reload(keep: Record<string, Set<string>> = {}) {
  if (!mayRead.value) return;
  loading.value = true;
  try {
    if (catalogKeys.value.length === 0) throw new Error("no permission catalog");
    const [roleRows, accounts] = await Promise.all([
      readAll("admin_roles", "name"),
      can(viewer.value, "admin_users:list") ? readAll("admin_users", "email").catch(() => null) : Promise.resolve(null),
    ]);
    rows.value = roleOrder(roleRows as RoleRow[]);
    holders.value = accounts
      ? accounts.reduce(
          (counts: Map<string, number>, account: { role: unknown }) =>
            counts.set(roleKey(account), (counts.get(roleKey(account)) ?? 0) + 1),
          new Map<string, number>(),
        )
      : null;
    held.value = Object.fromEntries(
      Object.entries(keep).filter(([name]) => rows.value.some((row) => row.name === name)),
    );
    error.value = false;
  } catch {
    error.value = true;
  } finally {
    loading.value = false;
    loaded.value = true;
  }
}
const unsaved = () =>
  Object.fromEntries(
    columns.value
      .filter((column) => changesOf(column.base, heldOf(column)).length > 0)
      .map((column) => [column.name, heldOf(column)]),
  );

function discard() {
  held.value = {};
  failure.value = "";
}

// Each changed role through admin_roles' update, so validateGrants, the ceilings and one audit row each still apply.
async function save() {
  if (saving.value) return;
  saving.value = true;
  failure.value = "";
  const changed = columns.value.filter(
    (column) => !column.wildcard && changesOf(column.base, heldOf(column)).length > 0,
  );
  try {
    const stored = new Map((await readAll("admin_roles", "name")).map((row: RoleRow) => [row.name, row.permissions]));
    const outcome = await saveEach(
      changed.map((column) => column.name),
      async (name) => {
        const column = changed.find((entry) => entry.name === name)!;
        const permissions = savedGrants(stored.get(name), column.base, heldOf(column), catalogKeys.value);
        const answer = await callAdminForthApi({
          path: "/update_record",
          method: "POST",
          body: { resourceId: "admin_roles", recordId: name, record: { permissions } },
        });
        return answer?.ok ? "" : String(answer?.error || "Not saved");
      },
    );
    const keep = Object.fromEntries(outcome.failed.map(({ name }) => [name, held.value[name]]));
    await reload(keep);
    failure.value = outcome.failed
      .map(({ name, error: reason }) => `${changed.find((entry) => entry.name === name)?.title}: ${reason}`)
      .join(" ");
    if (!outcome.failed.length) live.value = "Saved.";
  } catch {
    failure.value = "Not saved. Try again.";
  } finally {
    saving.value = false;
  }
}

// The column menus: popovers under their trigger. A keyboard open enters the menu; a pointer open leaves focus on the trigger.
const menuOpen = ref("");
let pointerOpen = false;
// Role names are lower-case identifiers (ck_admin_roles_name), so they are safe in an id.
const menuId = (name: string) => `roles-menu-${name}`;
const menuOf = (name: string) => document.getElementById(menuId(name));
const itemsOf = (name: string) =>
  [...(menuOf(name)?.querySelectorAll<HTMLButtonElement>(".roles-item") ?? [])].filter(
    (item) => item.getAttribute("aria-disabled") !== "true",
  );
function menuToggled(name: string, event: Event) {
  const opened = (event as ToggleEvent).newState === "open";
  if (opened) menuOpen.value = menuId(name);
  else if (menuOpen.value === menuId(name)) menuOpen.value = "";
  if (opened && !pointerOpen) itemsOf(name)[0]?.focus();
  pointerOpen = false;
}
function triggerKey(name: string, event: KeyboardEvent) {
  if (event.key !== "ArrowDown") return;
  event.preventDefault();
  if (menuOpen.value !== menuId(name))
    menuOf(name)?.showPopover({ source: event.currentTarget as HTMLElement } as never);
  else itemsOf(name)[0]?.focus();
}
function menuKey(event: KeyboardEvent) {
  if (NATIVE_FOCUSGROUP || !["ArrowDown", "ArrowUp", "Home", "End"].includes(event.key)) return;
  const list = [...(event.currentTarget as HTMLElement).querySelectorAll<HTMLButtonElement>(".roles-item")].filter(
    (item) => item.getAttribute("aria-disabled") !== "true",
  );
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
function pick(column: RoleColumn, act: RoleAct) {
  if (act.note) return;
  menuOf(column.name)?.hidePopover();
  if (act.id === "grant" || act.id === "revoke") {
    if (!locked(column))
      held.value = {
        ...held.value,
        [column.name]: flipped(heldOf(column), section.value?.keys ?? [], act.id === "grant"),
      };
    return;
  }
  void ask(act.id === "duplicate" ? "new" : act.id, column);
}

// The dialog.
const form = ref<HTMLDialogElement | null>(null);
const kind = ref<Kind | null>(null);
const target = ref<RoleColumn | null>(null);
const draft = ref({ name: "", desc: "", based: "", copy: false });
const refusal = ref("");
const sending = ref(false);

async function ask(next: Kind, column: RoleColumn | null = null) {
  const copy = next === "new" && column !== null;
  kind.value = next;
  target.value = next === "new" ? null : column;
  refusal.value = "";
  draft.value = {
    name: next === "edit" ? (column?.name ?? "") : "",
    desc: next === "edit" ? (column?.note ?? "") : "",
    based: copy ? column!.name : "",
    copy,
  };
  await nextTick();
  if (form.value && !form.value.open) form.value.showModal();
}

// Answers the refusal to show, or "" once done.
async function send(): Promise<string> {
  const { name, desc, based } = draft.value;
  if (kind.value === "new") {
    const wanted = name.trim();
    const bad = nameRefusal(
      wanted,
      rows.value.map((row) => row.name),
    );
    if (bad) return bad;
    const from = columns.value.find((column) => column.name === based);
    const permissions = from ? [...heldOf(from)].sort() : [];
    const answer = await callAdminForthApi({
      path: "/create_record",
      method: "POST",
      body: { resourceId: "admin_roles", record: { name: wanted, label: labelFor(wanted, desc), permissions } },
    });
    return answer?.ok ? "" : String(answer?.error || "The role was not created");
  }
  const role = target.value;
  if (!role) return "No such role";
  if (kind.value === "edit") {
    if (desc.trim() === role.note) return "";
    const answer = await callAdminForthApi({
      path: "/update_record",
      method: "POST",
      body: { resourceId: "admin_roles", recordId: role.name, record: { label: labelFor(role.name, desc) } },
    });
    return answer?.ok ? "" : String(answer?.error || "Not saved");
  }
  const answer = await callAdminForthApi({
    path: "/delete_record",
    method: "POST",
    body: { resourceId: "admin_roles", primaryKey: role.name },
  });
  return answer?.ok ? "" : String(answer?.error || "The role was not deleted");
}

async function submit() {
  if (!kind.value || sending.value) return;
  sending.value = true;
  refusal.value = "";
  const done = kind.value;
  const name = done === "new" ? draft.value.name.trim() : (target.value?.name ?? "");
  try {
    refusal.value = await send();
  } catch {
    refusal.value = "Not done. Try again.";
  }
  sending.value = false;
  if (refusal.value) return;
  form.value?.close();
  live.value = done === "new" ? `Role ${name} created.` : done === "edit" ? "Saved." : `Role ${name} deleted.`;
  await reload(unsaved());
}

// Unsaved switches are not grants: leaving asks first.
onBeforeRouteLeave(
  async () => changes.value === 0 || (await confirm({ message: "Leave without saving?", yes: "Leave", no: "Stay" })),
);
const beforeUnload = (event: BeforeUnloadEvent) => {
  if (changes.value > 0) event.preventDefault();
};
onMounted(() => {
  window.addEventListener("beforeunload", beforeUnload);
  void reload();
});
onBeforeUnmount(() => window.removeEventListener("beforeunload", beforeUnload));
</script>

<style scoped>
.roles-deny {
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
.roles-deny-title {
  margin: 0;
  font-size: 14px;
  line-height: 20px;
  font-weight: 600;
}
.roles-card {
  padding-bottom: 8px;
}
.roles-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px 16px;
  padding: 12px 16px;
}
.roles-legend {
  margin: 0;
  display: inline-flex;
  align-items: center;
  gap: 6px;
  color: #9aa7b4;
}
.roles-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 16px;
  min-height: 72px;
  box-sizing: border-box;
  padding: 12px 16px;
  border-top: 1px solid #212b35;
}
.roles-bar-text {
  flex: 1 1 260px;
  min-width: 0;
  margin: 0;
  display: flex;
  align-items: center;
  gap: 12px;
  min-height: 44px;
}
.roles-bar-words {
  min-width: 0;
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 0 12px;
}
.roles-picker {
  display: none;
  margin: 0 16px 8px;
}
.roles-none {
  margin: 0;
  padding: 24px 16px;
  border-top: 1px solid #212b35;
  text-align: center;
}
.roles-empty {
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

/* One column a role; a role column is 96 to 124 wide, so the table scrolls sideways before it squeezes. */
.roles-scroll {
  overflow-x: auto;
}
.roles-table {
  min-width: calc(196px + var(--roles-cols) * 104px);
}
.roles-grid {
  display: grid;
  grid-template-columns: minmax(140px, 1fr) repeat(var(--roles-cols), minmax(96px, 124px)) 16px;
  align-items: center;
  gap: 8px;
  padding: 0 16px;
  box-sizing: border-box;
}
.roles-headrow {
  min-height: 72px;
  color: #9aa7b4;
}
.roles-th-cell {
  position: relative;
  display: flex;
  flex-direction: column;
  align-items: center;
  min-width: 0;
}
.roles-th {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: 4px;
  min-width: 44px;
  min-height: 44px;
  padding: 0;
  border: 0;
  background: transparent;
  color: #9aa7b4;
  font: inherit;
  white-space: normal;
  text-align: center;
  cursor: pointer;
}
.roles-th:hover,
.roles-th[aria-expanded="true"] {
  color: #e9eef4;
}
.roles-count {
  margin-top: -2px;
  white-space: nowrap;
  font-variant-numeric: tabular-nums;
}
.roles-count-n {
  font-weight: 600;
  color: #e9eef4;
}
.roles-row {
  position: relative;
  min-height: 52px;
  border-top: 1px solid #212b35;
}
.roles-row:hover {
  background: #1c242d;
}
.roles-name {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}
/* The row's name is its button; its click area is the whole row, the switches sit above it. */
.roles-go {
  display: inline-flex;
  align-items: center;
  gap: 8px;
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
.roles-go::after {
  content: "";
  position: absolute;
  inset: 0;
}
.roles-cell {
  display: flex;
  justify-content: center;
}
.roles-chev {
  justify-self: end;
}
.roles-subrow {
  min-height: 44px;
}
.roles-subname {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  padding-left: 24px;
}
.roles-note {
  grid-column: 1 / -1;
  min-width: 0;
  padding: 0 0 16px 24px;
}

/* On is a filled track with the knob at the right, off a hollow one with it at the left, mixed a dash: they differ by shape too. */
.roles-switch {
  position: relative;
  z-index: 1;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  flex: none;
  width: 44px;
  height: 44px;
  padding: 0;
  border: 0;
  border-radius: 8px;
  background: transparent;
  cursor: pointer;
}
.roles-switch[aria-disabled="true"] {
  cursor: default;
}
.roles-track {
  position: relative;
  display: block;
  box-sizing: border-box;
  width: 36px;
  height: 20px;
  border-radius: 10px;
}
.roles-track[data-state="on"] {
  background: #e9eef4;
}
.roles-track[data-state="off"] {
  border: 2px solid #6b7785;
}
.roles-track[data-state="mixed"] {
  border: 2px solid #e9eef4;
}
.roles-knob {
  position: absolute;
  display: block;
}
.roles-track[data-state="on"] .roles-knob {
  left: 19px;
  top: 3px;
  width: 14px;
  height: 14px;
  border-radius: 50%;
  background: #151c23;
}
.roles-track[data-state="off"] .roles-knob {
  left: 2px;
  top: 2px;
  width: 12px;
  height: 12px;
  border-radius: 50%;
  background: #6b7785;
}
.roles-track[data-state="mixed"] .roles-knob {
  left: 10px;
  top: 6px;
  width: 12px;
  height: 4px;
  border-radius: 2px;
  background: #e9eef4;
}
.roles-dot {
  position: absolute;
  top: 6px;
  right: 0;
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: #f2b45c;
}

/* A role's menu: under its name and count, right edges aligned. */
.roles-pop {
  position-area: block-end span-inline-start;
  position-try-fallbacks: flip-block, flip-inline;
  inset: auto;
  margin: 22px 0 0;
  width: 220px;
  padding: 4px;
  box-sizing: border-box;
  border: 1px solid #2c3742;
  border-radius: 8px;
  background: #1c242d;
  color: #e9eef4;
  text-align: left;
}
.roles-pop-note {
  margin: 0;
  padding: 8px 12px 4px;
  color: #9aa7b4;
  white-space: normal;
}
.roles-pop-line {
  margin: 0;
  display: flex;
  justify-content: space-between;
  gap: 16px;
  padding: 4px 12px 8px;
  color: #9aa7b4;
  white-space: nowrap;
}
.roles-pop-line strong {
  font-weight: 600;
  color: #e9eef4;
  font-variant-numeric: tabular-nums;
}
.roles-pop-keys {
  margin: 0;
  padding: 0 12px 8px;
  color: #9aa7b4;
  overflow-wrap: anywhere;
}
.roles-item {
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
.roles-item[aria-disabled="true"] {
  color: #9aa7b4;
  cursor: default;
}
.roles-item:not([aria-disabled="true"]):hover {
  background: #2c3742;
}
.roles-item:focus-visible {
  outline-offset: -2px;
}

.roles-dialog {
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
.roles-dialog::backdrop {
  inset: var(--console-plate, 0px) 0 0 0;
  background: rgb(11 16 21 / 72%);
  overflow: hidden;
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
.dialog-icon:hover {
  color: #e9eef4;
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
.dialog-note {
  margin: 4px 0 0;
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
.roles-select {
  cursor: pointer;
  color-scheme: dark;
}
.s-field.roles-off {
  border-color: #2c3742;
  background: #151c23;
  color: #9aa7b4;
}
.roles-danger[class] {
  color: #ff8a80;
}

@media (max-width: 819px) {
  .roles-picker {
    display: block;
  }
  .roles-c:not(.roles-con) {
    display: none;
  }
  .roles-grid {
    grid-template-columns: minmax(0, 1fr) 96px 16px;
  }
  .roles-table {
    min-width: 0;
  }
  .roles-dialog {
    margin-top: calc(var(--console-plate, 0px) + 72px);
  }
}
</style>
