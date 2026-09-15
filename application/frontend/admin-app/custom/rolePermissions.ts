/**
 * The permission matrix's state rules, kept out of the component so they can be
 * tested without a Vue runtime.
 *
 * WHY THESE FOUR FUNCTIONS AND NOT THE REST. Everything else in
 * RolePermissions.vue is template. These are the parts that cost a hung page:
 * the editor both emits its value and reads it back through `record`, so the
 * value it emits comes round again as an incoming change. Getting that wrong
 * is not a wrong number on screen -- it is an infinite emit loop that freezes
 * the tab, which is exactly what happened on the wildcard role's edit page
 * before `emissionFor` and `adoptionOf` existed as separate, nullable answers.
 *
 * The rule both halves implement: NOTHING HAPPENS TWICE. An emission identical
 * to the last one is not sent, and an incoming value identical to the last
 * emission is not adopted. rolePermissions.test.ts feeds one's output into the
 * other and asserts the cycle stops.
 */

export const WILDCARD = "*";

/** The stored value as keys: an array, the same array as text, or nothing. */
export function keysFrom(value: unknown): string[] {
  let list: unknown = value;
  if (typeof list === "string") {
    try {
      list = JSON.parse(list);
    } catch {
      list = null;
    }
  }
  if (!Array.isArray(list)) return [];
  return list.filter((key): key is string => typeof key === "string" && key.length > 0);
}

/** The canonical form a set of keys is emitted and compared in. */
export function signatureOf(keys: Iterable<string>): string {
  return [...keys].sort().join("\n");
}

/**
 * The ticked set for a stored list: `*` ticks everything the catalog has, and a
 * key the catalog no longer contains is dropped rather than carried back into a
 * save the backend would refuse.
 */
export function selectionFrom(keys: readonly string[], allKeys: readonly string[]): Set<string> {
  if (keys.includes(WILDCARD)) return new Set(allKeys);
  const known = new Set(allKeys);
  return new Set(keys.filter((key) => known.has(key)));
}

/**
 * What to emit for the current selection, or null to stay silent.
 *
 * Silence when the value has not changed is the whole loop prevention: an emit
 * lands on the record, the record wakes the watcher, and the watcher would emit
 * again. `echo` is the signature of the last emission, or null before the
 * first.
 */
export function emissionFor(
  selected: Iterable<string>,
  echo: string | null,
): { keys: string[]; echo: string } | null {
  const keys = [...selected].sort();
  const signature = keys.join("\n");
  if (signature === echo) return null;
  return { keys, echo: signature };
}

/**
 * What to adopt from an incoming value, or null when it is our own echo.
 *
 * The distinction matters beyond the loop: `wildcard` stays true after the
 * expansion is emitted, because the notice above the grid depends on it, so a
 * caller that re-expands "whenever wildcard is true" re-expands forever. Only
 * an adoption -- a value that actually came from outside -- may trigger it.
 */
export function adoptionOf(
  value: unknown,
  echo: string | null,
  allKeys: readonly string[],
): { wildcard: boolean; strays: string[]; selected: Set<string> } | null {
  const keys = keysFrom(value);
  if (signatureOf(keys) === echo) return null;
  const wildcard = keys.includes(WILDCARD);
  const known = new Set(allKeys);
  return {
    wildcard,
    strays: wildcard ? [] : [...new Set(keys.filter((key) => !known.has(key)))],
    selected: selectionFrom(keys, allKeys),
  };
}
