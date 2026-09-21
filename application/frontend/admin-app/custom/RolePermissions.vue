<template>
  <!-- The injected area supplies a dim default text colour in dark mode, so the
       root names its own; every coloured element below carries a light+dark pair. -->
  <div class="role-permissions-editor w-full min-w-0 space-y-5 text-consoleText" :data-editable="editable">
    <div class="permission-summary">
      <div>
        <h2 class="permission-eyebrow">{{ editable ? 'Granted' : 'Access granted by this role' }}</h2>
        <p class="permission-total">{{ selectedCount }} <span>of {{ allKeys.length }}</span></p>
        <p class="text-xs text-consoleTextDim">{{ selectedHighRiskCount }} {{ selectedHighRiskCount === 1 ? 'permission writes' : 'permissions write' }} or {{ selectedHighRiskCount === 1 ? 'reveals' : 'reveal' }} data</p>
      </div>
      <p v-if="editable" role="status" aria-live="polite" class="text-sm" :class="changedCount ? 'text-consoleWarning' : 'text-consoleTextDim'">
        {{ changedCount ? `${changedCount} changed, not saved` : 'No unsaved permission changes' }}
      </p>
      <p v-else class="permission-read-description text-consoleTextDim">Everyone assigned this role receives the access shown below. Changes to the role apply to all of those accounts.</p>
    </div>
    <div class="permission-legend text-xs text-consoleTextDim">
      <span>✓ granted</span>
      <p class="flex items-center gap-1.5">
        <span
          class="h-2.5 w-2.5 shrink-0 rounded ring-1 ring-pillWarningEdge bg-pillWarningFill"
          aria-hidden="true"
        />
        {{ editable ? 'Boxed — this grant writes or reveals data. Marked, never blocked.' : 'Boxed checkmark — permission to write or reveal data' }}
      </p>
      <span v-if="!editable">– not granted</span>
      <span>— the action does not exist for that subject</span>
    </div>
    <p v-if="editable" class="text-xs text-consoleTextDim">Column and row boxes set every cell they head. Nothing is written until you save.</p>

    <p
      v-if="wildcard"
      :role="editable ? 'alert' : 'note'"
      class="rounded border border-pillWarningEdge bg-pillWarningFill p-2 text-sm text-consoleWarning"
    >
      <template v-if="editable">This role holds every permission there is, through the <code>*</code> bootstrap grant, so every
      box below starts ticked. Saving this role from the console replaces the wildcard with exactly
      the list shown here — what the role can do today, spelled out.</template>
      <template v-else><strong>Unrestricted access.</strong> The stored <code>*</code> grant includes every permission in this console, including permissions added in the future. The matrix shows the access available today.</template>
    </p>

    <p v-if="strays.length > 0 && allKeys.length > 0" class="text-sm text-consoleTextDim">
      {{ strays.length }} stored key{{ strays.length === 1 ? "" : "s" }} no longer exist in this
      console and grant nothing: <code class="break-all">{{ strays.join(", ") }}</code>.<template v-if="editable"> Saving drops
      {{ strays.length === 1 ? "it" : "them" }}.</template>
    </p>

    <div v-if="offerBasedOn && (roles.length > 0 || basedOnError)" class="space-y-1">
      <!-- The caption is a sibling, not a parent: afcl Select renders its own
           label per option, so an outer label nests labels and turns the
           caption into a click target that toggles the dropdown. No `for`
           either: Select's inner input carries a hardcoded, shared id. -->
      <template v-if="roles.length > 0">
        <p class="block text-sm font-medium text-consoleText">Based on</p>
        <Select
          class="mt-1 w-full sm:w-96"
          v-model="basedOn"
          :options="roles"
          placeholder="Start from an existing role"
          @update:modelValue="copyFrom"
        />
      </template>
      <p v-if="basedOnError" role="alert" class="text-sm text-consoleNegative">
        {{ basedOnError }}
      </p>
      <p v-else class="text-xs text-consoleTextDim">
        Replaces the ticks below with that role's permissions. Nothing is linked: the two roles drift
        apart from here.
      </p>
    </div>

    <p v-if="grid.length === 0" class="text-sm text-consoleTextDim" role="status">
      {{ editable ? 'The permission catalog is unavailable, so there is nothing to select.' : 'The permission catalog is unavailable. This view cannot describe the role’s effective access.' }} Reload the page to try again.
    </p>

    <section v-for="(section, sectionIndex) in grid" :key="sectionIndex" class="permission-section">
      <div class="permission-section-heading">
        <label v-if="editable" class="permission-select-all">
          <input type="checkbox" :checked="section.keys.length > 0 && countOf(section.keys) === section.keys.length" :indeterminate="countOf(section.keys) > 0 && countOf(section.keys) < section.keys.length" @change="apply(section.keys, ($event.target as HTMLInputElement).checked)" />
          <span class="sr-only">All {{ section.title }} permissions</span>
        </label>
        <h3 class="text-sm font-semibold text-consoleText">{{ section.title }}</h3>
        <span class="text-xs tabular-nums text-consoleTextDim">
          {{ countOf(section.keys) }} of {{ section.keys.length }}{{ editable ? '' : ' granted' }}
        </span>
        <span v-if="editable" class="ml-auto text-xs text-consoleTextFaint">Section {{ sectionIndex + 1 }} of {{ grid.length }}</span>
      </div>

      <p v-if="section.note" class="px-3 py-2 text-xs text-consoleTextDim">
        {{ section.note }}
      </p>

      <!-- The box scrolls sideways only where it has to. An overflow-x
           container is a scroll container on BOTH axes, which would anchor the
           sticky header below to a box that never scrolls vertically and
           silently do nothing; above `sm` the table fits its 34rem minimum. -->
      <div class="permission-scroll overflow-x-auto" :tabindex="editable ? undefined : 0" :role="editable ? undefined : 'region'" :aria-label="editable ? undefined : `${section.title} permissions; scroll horizontally on small screens`">
        <!-- Sized to its content, not to the band: stretched to 1900px the
             Subject column took 1169px and left a section's single tick ~700px
             from the label it belongs to, with nothing in between. -->
        <table class="permission-table min-w-[34rem] text-left text-sm text-consoleText" :class="{ 'permission-table-single': !editable && section.columns.length === 1 }">
          <caption v-if="!editable" class="sr-only">{{ section.title }}: {{ countOf(section.keys) }} of {{ section.keys.length }} permissions granted</caption>
          <thead class="sticky top-14 z-10 bg-consoleSurface text-xs uppercase text-consoleTextDim">
            <tr>
              <th scope="col" class="py-2 pr-4 font-medium">Subject</th>
              <th
                v-for="column in section.columns"
                :key="column.id"
                scope="col"
                class="px-2 py-2 text-center font-medium"
              >
                <label v-if="editable && column.keys.length" class="permission-column-toggle">
                  <input type="checkbox" :checked="countOf(column.keys) === column.keys.length" :indeterminate="countOf(column.keys) > 0 && countOf(column.keys) < column.keys.length" @change="apply(column.keys, ($event.target as HTMLInputElement).checked)" />
                  <span>{{ column.label }}</span>
                  <span class="sr-only"> — all {{ section.title }} subjects</span>
                </label>
                <span v-else>{{ column.label }}</span>
              </th>
            </tr>
          </thead>
          <tbody>
            <tr
              v-for="row in section.rows"
              :key="row.id"
              class="border-t border-consoleLine"
            >
              <th scope="row" class="py-2 pr-4 align-top text-left font-normal">
                <div class="flex items-center gap-2 font-medium text-consoleText">
                  <label v-if="editable" class="permission-select-all">
                    <input type="checkbox" :checked="row.keys.length > 0 && countOf(row.keys) === row.keys.length" :indeterminate="countOf(row.keys) > 0 && countOf(row.keys) < row.keys.length" @change="apply(row.keys, ($event.target as HTMLInputElement).checked)" />
                    <span class="sr-only">All {{ row.label }} permissions</span>
                  </label>
                  {{ row.label }}
                </div>
                <div class="permission-subject-key font-mono text-xs text-consoleTextFaint" :class="editable ? 'pl-9' : ''">{{ row.id }}</div>
                <div v-if="row.description && !section.note" class="max-w-md text-xs text-consoleTextDim">
                  {{ row.description }}
                </div>
              </th>
              <td
                v-for="(cell, cellIndex) in row.cells"
                :key="cellIndex"
                class="px-2 py-1 align-top text-center"
                :title="cell.title"
              >
                <template v-if="cell.missing">
                  <span class="text-consoleTextDim" aria-hidden="true">—</span>
                  <span class="sr-only">{{ cell.title }}</span>
                </template>
                <!-- A native label around a native box, because the target has
                     to be the cell and not the 16px tick: this is the form
                     that decides who can move money, and afcl's Checkbox
                     renders a `for` label of its own, which cannot be nested
                     inside another one. The box keeps its 16px look. -->
                <label
                  v-else-if="editable"
                  class="relative mx-auto flex h-8 w-8 cursor-pointer items-center justify-center rounded"
                  :class="cell.high ? HIGH_CHIP : ''"
                >
                  <input
                    type="checkbox"
                    class="h-4 w-4 cursor-pointer accent-consoleLink [color-scheme:dark]"
                    :checked="selected.has(cell.key)"
                    @change="toggle(cell.key, $event)"
                  />
                  <span class="sr-only">{{ cell.label }}</span>
                  <span v-if="originalSelected.has(cell.key) !== selected.has(cell.key)" class="permission-change" :class="selected.has(cell.key) ? 'text-consolePositive' : 'text-consoleWarning'">{{ selected.has(cell.key) ? 'added' : 'removed' }}</span>
                </label>
                <template v-else>
                  <!-- Read mode drew the high-risk tick in amber and the rest
                       in green: one glyph, one size, one position, hue the only
                       difference. The edit page already rings the high-risk
                       cell; the same ring belongs on the grant an access review
                       is reading. -->
                  <span
                    class="mx-auto flex h-7 w-7 items-center justify-center rounded"
                    :class="cell.high && selected.has(cell.key) ? HIGH_CHIP : ''"
                  >
                    <svg
                      v-if="selected.has(cell.key)"
                      class="h-4 w-4"
                      :class="cell.high ? 'text-consoleWarning text-consoleWarning' : 'text-consolePositive text-consolePositive'"
                      viewBox="0 0 24 24"
                      fill="none"
                      stroke="currentColor"
                      stroke-width="2.5"
                      aria-hidden="true"
                    >
                      <path stroke-linecap="round" stroke-linejoin="round" d="M5 13l4 4L19 7" />
                    </svg>
                    <span v-else class="text-consoleTextDim" aria-hidden="true">–</span>
                  </span>
                  <span class="sr-only">
                    {{ cell.label }}: {{ selected.has(cell.key) ? (cell.high ? "granted; writes or reveals data" : "granted") : "not granted" }}
                  </span>
                </template>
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
import { Select } from "@/afcl";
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

/** High risk, said with a shape as well as a hue. */
const HIGH_CHIP = "ring-1 ring-pillWarningEdge bg-pillWarningFill ring-pillWarningEdge bg-pillWarningFill";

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
    // Twelve rows carrying one identical sentence is one sentence. The
    // Sensitive fields section says the same thing under every row it has,
    // which roughly doubles the height of the tallest section on a page that
    // is already three screens long, and says nothing after the first read.
    const first = rows[0]?.description ?? "";
    const note = first !== "" && rows.every((row) => row.description === first) ? first : "";
    return {
      title: section.title,
      note,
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
const originalSelected = ref(new Set<string>());
const wildcard = ref(false);
const strays = ref<string[]>([]);
const selectedCount = computed(() => selected.value.size);
const selectedHighRiskCount = computed(() => new Set(grid.value.flatMap((section) => section.rows.flatMap((row) => row.cells.filter((cell) => cell.high && selected.value.has(cell.key)).map((cell) => cell.key)))).size);
const changedCount = computed(() => allKeys.value.filter((key) => originalSelected.value.has(key) !== selected.value.has(key)).length);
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
  originalSelected.value = new Set(adoption.selected);
  return true;
}

/** The stored value cannot be saved as it stands, so emit the grid's own list. */
const needsRewrite = () =>
  // Never rewrite against an empty catalog: every stored key would read as a
  // stray and the emission would be [], wiping the role's grants on save.
  allKeys.value.length > 0 && (wildcard.value || strays.value.length > 0);

function toggle(key: string, event: Event) {
  apply([key], (event.target as HTMLInputElement).checked);
}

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

<style scoped>
/* Only the resource group hosting this editor loses the vendor label/value
   columns. The nested permission tables keep their own headers and labels. */
:global(.af-resource-parent div:has(> table > tbody > tr > td .role-permissions-editor)) { border:0; border-radius:0; overflow:visible; }
:global(.af-resource-parent table:has(.role-permissions-editor)),
:global(.af-resource-parent table:has(.role-permissions-editor) > tbody),
:global(.af-resource-parent table:has(.role-permissions-editor) > tbody > tr) { display:block; width:100%; }
:global(.af-resource-parent table:has(.role-permissions-editor) > thead),
:global(.af-resource-parent table:has(.role-permissions-editor) > tbody > tr > td:first-child) { display:none; }
:global(.af-resource-parent table:has(.role-permissions-editor) > tbody > tr > td:last-child) { display:block; width:100%; padding:0 !important; white-space:normal; }
:global(.af-resource-parent:has(.role-permissions-editor) form > .flex > div:first-child) { max-width:800px; }
/* Reposition the existing action bar; its native validation, save handler and
   leave guard stay intact. Read-only role views retain their normal toolbar. */
:global(.af-resource-parent > .relative:has(.role-permissions-editor[data-editable="true"])) { display:flex; flex-direction:column; }
:global(.af-resource-parent > .relative:has(.role-permissions-editor[data-editable="true"]) > div:first-child) { order:2; position:sticky; bottom:0; z-index:20; margin-top:20px; padding:12px 0; border-top:1px solid #2C3742; background:#0E1318; }
:global(.af-resource-parent > .relative:has(.role-permissions-editor[data-editable="true"]) > div:first-child > div:first-child) { justify-content:flex-end; margin-bottom:0; }
:global(.af-resource-parent > .relative:has(.role-permissions-editor[data-editable="true"]) > div:first-child nav) { margin-right:auto; }
:global(.af-resource-parent > .relative:has(.role-permissions-editor[data-editable="true"]) > div:first-child > div:first-child > div > button:nth-of-type(2)) { color:#0B1015; background:#6BA6FF; border-color:#6BA6FF; }
:global(.af-resource-parent > .relative:has(.role-permissions-editor[data-editable="true"]) > div:first-child > div:first-child > div > button:nth-of-type(2):hover:not(:disabled)) { background:#91BDFF; border-color:#91BDFF; }
.permission-summary { display:flex; align-items:center; justify-content:space-between; gap:16px; padding:16px; border:1px solid #2C3742; border-radius:6px; background:#151C23; }
.permission-eyebrow { color:#9AA7B4; font-size:12px; text-transform:uppercase; letter-spacing:.06em; }
.permission-total { margin:3px 0; font:600 24px ui-monospace,monospace; }
.permission-total span { font-size:14px; color:#9AA7B4; font-weight:400; }
.permission-read-description { max-width:28rem; font-size:13px; line-height:1.6; }
.permission-legend { display:flex; flex-wrap:wrap; gap:8px 24px; }
.permission-section { border:1px solid #2C3742; border-radius:6px; background:#151C23; }
.permission-section-heading { min-height:42px; display:flex; align-items:center; flex-wrap:wrap; gap:8px; padding:4px 12px; background:#1C242D; border-bottom:1px solid #2C3742; border-radius:6px 6px 0 0; }
.permission-table { width:100%; table-layout:fixed; }
/* Keep absolute screen-reader labels inside the horizontal scroll region. */
.permission-scroll { position:relative; }
.permission-table th:first-child { width:36%; padding-left:12px; }
.permission-table tbody td { padding-top:6px; padding-bottom:16px; vertical-align:middle; }
:global(html.dark .af-resource-parent .role-permissions-editor .permission-table th) { padding:7px 8px; }
:global(html.dark .af-resource-parent .role-permissions-editor .permission-table th:first-child) { padding-left:12px; }
:global(html.dark .af-resource-parent .role-permissions-editor .permission-table td) { padding:6px 8px 16px; }
.permission-select-all { display:inline-flex; width:28px; height:28px; align-items:center; justify-content:center; cursor:pointer; flex-shrink:0; }
.permission-column-toggle { display:flex; align-items:center; justify-content:center; gap:6px; min-height:32px; cursor:pointer; }
input[type=checkbox] { width:15px; height:15px; accent-color:#6BA6FF; color-scheme:dark; cursor:pointer; }
.permission-change { position:absolute; top:31px; left:50%; transform:translateX(-50%); font-size:10px; line-height:12px; }
.role-permissions-editor[data-editable="false"] .permission-summary { align-items:flex-start; }
.role-permissions-editor[data-editable="false"] .permission-total { margin:6px 0; }
.role-permissions-editor[data-editable="false"] .permission-legend { line-height:1.6; }
.role-permissions-editor[data-editable="false"] .permission-table thead { position:static; }
.role-permissions-editor[data-editable="false"] .permission-table-single { min-width:0; }
.role-permissions-editor[data-editable="false"] .permission-table-single th:first-child { width:auto; }
.role-permissions-editor[data-editable="false"] .permission-table-single th:last-child { width:7rem; }
.role-permissions-editor[data-editable="false"] .permission-subject-key { overflow-wrap:anywhere; margin-top:3px; }
.role-permissions-editor[data-editable="false"] .permission-section-heading { min-height:48px; padding:8px 12px; }
.role-permissions-editor[data-editable="false"] .permission-scroll:focus-visible { outline:2px solid #6BA6FF; outline-offset:-2px; }
:global(html.dark .af-resource-parent .role-permissions-editor[data-editable="false"] .permission-table tbody th),
:global(html.dark .af-resource-parent .role-permissions-editor[data-editable="false"] .permission-table tbody td) { padding-top:10px; padding-bottom:10px; vertical-align:middle; }
@media(max-width:600px) { .permission-summary { align-items:flex-start; flex-direction:column; } }
</style>
