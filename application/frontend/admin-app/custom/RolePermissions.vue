<template>
  <!-- The injected area supplies a dim default text colour in dark mode, so the
       root names its own; every coloured element below carries a light+dark pair. -->
  <div class="w-full min-w-0 space-y-5 text-gray-900 dark:text-gray-100">
    <div class="flex flex-wrap items-center justify-between gap-x-4 gap-y-1">
      <p class="text-sm font-medium text-gray-900 dark:text-gray-100">
        {{ selectedCount }} of {{ allKeys.length }} permissions selected
      </p>
      <p class="flex items-center gap-1.5 text-xs text-gray-500 dark:text-gray-400">
        <span
          class="h-2.5 w-2.5 shrink-0 rounded ring-1 ring-amber-400 dark:ring-amber-500 bg-amber-50 dark:bg-amber-950"
          aria-hidden="true"
        />
        Amber marks a permission that writes or reveals data. It is marked, never blocked.
      </p>
    </div>

    <p
      v-if="wildcard"
      role="alert"
      class="rounded border border-amber-300 bg-amber-50 p-2 text-sm text-amber-800 dark:border-amber-700 dark:bg-amber-950 dark:text-amber-200"
    >
      This role holds every permission there is, through the <code>*</code> bootstrap grant, so every
      box below starts ticked. Saving this role from the console replaces the wildcard with exactly
      the list shown here — what the role can do today, spelled out.
    </p>

    <p v-if="strays.length > 0 && allKeys.length > 0" class="text-sm text-gray-500 dark:text-gray-400">
      {{ strays.length }} stored key{{ strays.length === 1 ? "" : "s" }} no longer exist in this
      console and grant nothing: <code class="break-all">{{ strays.join(", ") }}</code>. Saving drops
      {{ strays.length === 1 ? "it" : "them" }}.
    </p>

    <div v-if="offerBasedOn && (roles.length > 0 || basedOnError)" class="space-y-1">
      <!-- The caption is a sibling, not a parent: afcl Select renders its own
           label per option, so an outer label nests labels and turns the
           caption into a click target that toggles the dropdown. No `for`
           either: Select's inner input carries a hardcoded, shared id. -->
      <template v-if="roles.length > 0">
        <p class="block text-sm font-medium text-gray-900 dark:text-gray-100">Based on</p>
        <Select
          class="mt-1 w-full sm:w-96"
          v-model="basedOn"
          :options="roles"
          placeholder="Start from an existing role"
          @update:modelValue="copyFrom"
        />
      </template>
      <p v-if="basedOnError" role="alert" class="text-sm text-red-700 dark:text-red-300">
        {{ basedOnError }}
      </p>
      <p v-else class="text-xs text-gray-500 dark:text-gray-400">
        Replaces the ticks below with that role's permissions. Nothing is linked: the two roles drift
        apart from here.
      </p>
    </div>

    <p v-if="grid.length === 0" class="text-sm text-gray-500 dark:text-gray-400">
      No permission catalog reached this editor, so there is nothing to tick. The grid is derived
      from the console's own configuration at boot.
    </p>

    <section v-for="(section, sectionIndex) in grid" :key="sectionIndex" class="space-y-2">
      <div class="flex flex-wrap items-baseline gap-x-3 gap-y-1">
        <h3 class="text-sm font-semibold text-gray-900 dark:text-gray-100">{{ section.title }}</h3>
        <span class="text-xs tabular-nums text-gray-500 dark:text-gray-400">
          {{ countOf(section.keys) }}/{{ section.keys.length }}
        </span>
        <span v-if="editable" class="flex items-center gap-2">
          <button type="button" :class="LINK" @click="apply(section.keys, true)">Select all</button>
          <button type="button" :class="LINK" @click="apply(section.keys, false)">Clear</button>
        </span>
      </div>

      <!-- Each table scrolls inside its own box; the page never scrolls sideways. -->
      <div class="overflow-x-auto">
        <table class="w-full min-w-[34rem] text-left text-sm text-gray-900 dark:text-gray-100">
          <thead class="text-xs uppercase text-gray-500 dark:text-gray-400">
            <tr>
              <th scope="col" class="py-2 pr-4 font-medium">Subject</th>
              <th
                v-for="column in section.columns"
                :key="column.id"
                scope="col"
                class="px-2 py-2 text-center font-medium"
              >
                <div>{{ column.label }}</div>
                <div v-if="editable" class="mt-0.5 flex justify-center gap-1.5 normal-case">
                  <button type="button" :class="LINK" @click="apply(column.keys, true)">All</button>
                  <button type="button" :class="LINK" @click="apply(column.keys, false)">Clear</button>
                </div>
              </th>
              <th v-if="editable" scope="col" class="px-2 py-2 font-medium">
                <span class="sr-only">Whole row</span>
              </th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="row in section.rows"
              :key="row.id"
              class="border-t border-gray-200 dark:border-gray-700"
            >
              <th scope="row" class="py-2 pr-4 align-top text-left font-normal">
                <div class="font-medium text-gray-900 dark:text-gray-100">{{ row.label }}</div>
                <div v-if="row.description" class="max-w-md text-xs text-gray-500 dark:text-gray-400">
                  {{ row.description }}
                </div>
              </th>
              <td
                v-for="(cell, cellIndex) in row.cells"
                :key="cellIndex"
                class="px-2 py-2 align-top text-center"
                :title="cell.title"
              >
                <template v-if="cell.missing">
                  <span class="text-gray-400 dark:text-gray-500" aria-hidden="true">—</span>
                  <span class="sr-only">{{ cell.title }}</span>
                </template>
                <span
                  v-else-if="editable"
                  class="inline-flex items-center justify-center rounded py-0.5 pl-2"
                  :class="cell.high ? 'ring-1 ring-amber-400 bg-amber-50 dark:ring-amber-500 dark:bg-amber-950' : ''"
                >
                  <Checkbox
                    :modelValue="selected.has(cell.key)"
                    @update:modelValue="(on) => apply([cell.key], on)"
                  >
                    <span class="sr-only">{{ cell.label }}</span>
                  </Checkbox>
                </span>
                <template v-else>
                  <svg
                    v-if="selected.has(cell.key)"
                    class="mx-auto h-4 w-4"
                    :class="cell.high ? 'text-amber-600 dark:text-amber-400' : 'text-green-700 dark:text-green-400'"
                    viewBox="0 0 24 24"
                    fill="none"
                    stroke="currentColor"
                    stroke-width="2.5"
                    aria-hidden="true"
                  >
                    <path stroke-linecap="round" stroke-linejoin="round" d="M5 13l4 4L19 7" />
                  </svg>
                  <span v-else class="text-gray-400 dark:text-gray-500" aria-hidden="true">–</span>
                  <span class="sr-only">
                    {{ cell.label }}: {{ selected.has(cell.key) ? "granted" : "not granted" }}
                  </span>
                </template>
              </td>
              <td v-if="editable" class="whitespace-nowrap px-2 py-2 align-top text-right">
                <button type="button" :class="LINK" @click="apply(row.keys, true)">All</button>
                <button type="button" :class="LINK" @click="apply(row.keys, false)">Clear</button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </section>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { Checkbox, Select } from "@/afcl";
import { callAdminForthApi } from "@/utils";
import {
  WILDCARD,
  adoptionOf,
  emissionFor,
  keysFrom,
  selectionFrom,
} from "./rolePermissions";

/**
 * The permission matrix for one console role: sixty-odd keys as a grid of
 * checkboxes, one table per section, one row per subject, one column per action.
 *
 * The grid's SHAPE is not fetched. resources/admin_roles.ts derives it from the
 * live configuration at boot and hands it over in `meta.catalog`, so the editor
 * cannot disagree with the console it is editing, and a `null` cell means no
 * such key exists rather than "not granted".
 *
 * The same file serves show, create and edit; `meta.readonly` says which.
 */

type PermissionRisk = "normal" | "high";

interface CatalogSubject {
  id: string;
  label: string;
  description?: string;
  cells: Record<string, { key: string; risk: PermissionRisk } | null>;
}

interface CatalogSection {
  title: string;
  actions: { id: string; label: string }[];
  subjects: CatalogSubject[];
}

// The custom-field-component contract (ColumnValueInput.vue). Note that the
// SHOW page renders custom components through ShowTable.vue, which passes
// `record` and `meta` but NO `value` -- hence valueOf() below.
const props = defineProps<{
  column?: unknown;
  value?: unknown;
  record?: unknown;
  meta?: unknown;
  resource?: unknown;
  adminUser?: unknown;
  readonly?: boolean;
}>();
const emit = defineEmits<{ (e: "update:value", value: string[]): void }>();

const LINK =
  "rounded text-xs font-medium text-blue-700 hover:underline dark:text-blue-400 mx-0.5";

const meta = computed(() => (props.meta ?? {}) as { catalog?: CatalogSection[]; readonly?: boolean });
const sections = computed<CatalogSection[]>(() =>
  Array.isArray(meta.value.catalog) ? meta.value.catalog : [],
);
const editable = computed(() => meta.value.readonly !== true && props.readonly !== true);

function valueOf(): unknown {
  if (props.value !== undefined && props.value !== null) return props.value;
  const name = (props.column as { name?: unknown } | undefined)?.name;
  const column = typeof name === "string" && name.length > 0 ? name : "permissions";
  return (props.record as Record<string, unknown> | undefined)?.[column];
}
const rawValue = computed(() => valueOf());

/** The template's whole vocabulary, so no lookup happens during render. */
const grid = computed(() =>
  sections.value.map((section) => {
    const actions = Array.isArray(section.actions) ? section.actions : [];
    const subjects = Array.isArray(section.subjects) ? section.subjects : [];
    const rows = subjects.map((subject) => {
      const cells = actions.map((action) => {
        const cell = subject.cells?.[action.id] ?? null;
        const label = `${subject.label} — ${action.label}`;
        if (!cell) {
          return {
            missing: true,
            key: "",
            high: false,
            label,
            title: `${action.label} does not exist for ${subject.label}.`,
          };
        }
        return {
          missing: false,
          key: cell.key,
          high: cell.risk === "high",
          label,
          title:
            cell.risk === "high"
              ? `${cell.key} — high risk: this writes or reveals data.`
              : cell.key,
        };
      });
      return {
        id: subject.id,
        label: subject.label,
        description: subject.description,
        cells,
        keys: cells.filter((cell) => !cell.missing).map((cell) => cell.key),
      };
    });
    return {
      title: section.title,
      rows,
      columns: actions.map((action, actionIndex) => ({
        id: action.id,
        label: action.label,
        keys: rows
          .map((row) => row.cells[actionIndex])
          .filter((cell) => cell && !cell.missing)
          .map((cell) => cell.key),
      })),
      keys: rows.flatMap((row) => row.keys),
    };
  }),
);
const allKeys = computed(() => [...new Set(grid.value.flatMap((section) => section.keys))]);

const selected = ref(new Set<string>());
const wildcard = ref(false);
const strays = ref<string[]>([]);
const selectedCount = computed(() => selected.value.size);
const countOf = (keys: readonly string[]) => keys.filter((key) => selected.value.has(key)).length;

// What we last emitted, so the value coming back through `record` is not read
// as an outside change (which would clear the wildcard notice on first tick).
// Null, not "", so that an empty incoming list is still a real first sync.
let echo: string | null = null;

function emitNow() {
  // Null when nothing changed: see emissionFor in rolePermissions.ts, which is
  // where the loop this prevents is documented and tested.
  const emission = emissionFor(selected.value, echo);
  if (!emission) return;
  echo = emission.echo;
  emit("update:value", emission.keys);
}

/** True when an OUTSIDE value was adopted; false when it was our own echo. */
function syncFrom(value: unknown): boolean {
  const adoption = adoptionOf(value, echo, allKeys.value);
  if (!adoption) return false;
  wildcard.value = adoption.wildcard;
  strays.value = adoption.strays;
  selected.value = adoption.selected;
  return true;
}

/** The stored value cannot be saved as it stands, so emit the grid's own list. */
const needsRewrite = () =>
  // Never rewrite against an empty catalog: every stored key would read as a
  // stray and the emission would be [], wiping the role's grants on save.
  allKeys.value.length > 0 && (wildcard.value || strays.value.length > 0);

function apply(keys: readonly string[], on: boolean) {
  for (const key of keys) {
    if (!key) continue;
    if (on) selected.value.add(key);
    else selected.value.delete(key);
  }
  emitNow();
}

// The record may not have loaded yet on the edit page, so the incoming value is
// watched rather than read once -- a snapshot taken too early would emit an
// empty list over a real role's grants.
syncFrom(rawValue.value);
watch(rawValue, (value) => {
  // Only an outside change may trigger the rewrite. `wildcard` and `strays`
  // stay set after it -- the notices above the grid depend on them -- so
  // re-emitting whenever either is set re-emits forever.
  if (syncFrom(value) && needsRewrite() && editable.value) emitNow();
});

/* ---------------- Based on: start from an existing role ---------------- */

// Create page or edit page, read once at setup: the name is typed by hand on
// create, and a reactive check would make the control vanish mid-form.
const creating = !(props.record as { name?: unknown } | undefined)?.name;
const offerBasedOn = computed(() => editable.value && creating);
const roles = ref<{ label: string; value: string }[]>([]);
const rolePermissions = new Map<string, string[]>();
const basedOn = ref<string | null>(null);
const basedOnError = ref("");

async function loadRoles() {
  try {
    // Same shape as RecentTransactions.vue: AdminForth's own list endpoint, so
    // the resource's gates and hooks apply here too. `permissions` is returned
    // even though it is hidden from the list page -- only backendOnly columns
    // are stripped.
    const answer = await callAdminForthApi({
      path: "/get_resource_data",
      method: "POST",
      body: {
        source: "list",
        resourceId: "admin_roles",
        limit: 100,
        offset: 0,
        filters: [],
        sort: [{ field: "name", direction: "asc" }],
      },
    });
    if (!answer || answer.error) {
      basedOnError.value = "Existing roles could not be read; tick the permissions below by hand.";
      return;
    }
    const rows: Record<string, unknown>[] = Array.isArray(answer.data) ? answer.data : [];
    for (const row of rows) {
      const name = typeof row.name === "string" ? row.name : "";
      if (!name) continue;
      rolePermissions.set(name, keysFrom(row.permissions));
      const label = typeof row.label === "string" && row.label ? `${name} — ${row.label}` : name;
      roles.value.push({ value: name, label });
    }
  } catch (cause: unknown) {
    console.error(`role list failed: ${cause instanceof Error ? cause.message : String(cause)}`);
    basedOnError.value = "Existing roles could not be read; tick the permissions below by hand.";
  }
}

function copyFrom(name: unknown) {
  // The Select clears its own value while searching; that is not a choice.
  const keys = rolePermissions.get(typeof name === "string" ? name : "");
  if (!keys) return;
  selected.value = selectionFrom(keys, allKeys.value);
  wildcard.value = false;
  strays.value = [];
  emitNow();
}

onMounted(() => {
  // A wildcard role has to leave this editor as the explicit list the grid
  // shows: the backend refuses `*` on save, so the expansion is emitted now
  // rather than waiting for a tick that may never come. Stray keys are the
  // same case -- validateGrants refuses them too, and the notice above the
  // grid promises saving drops them.
  if (needsRewrite() && editable.value) emitNow();
  if (offerBasedOn.value) void loadRoles();
});
</script>
