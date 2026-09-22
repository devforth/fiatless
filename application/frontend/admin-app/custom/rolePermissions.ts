// The editor reads its own emission back through `record`, so a careless emit loops forever and freezes the tab.
// Rule: an emission equal to the last is not sent, and an incoming value equal to the last emission is not adopted.

export const WILDCARD = "*";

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

export function signatureOf(keys: Iterable<string>): string {
  return [...keys].sort().join("\n");
}

// Unknown keys are dropped: the backend would refuse them on save.
export function selectionFrom(keys: readonly string[], allKeys: readonly string[]): Set<string> {
  if (keys.includes(WILDCARD)) return new Set(allKeys);
  const known = new Set(allKeys);
  return new Set(keys.filter((key) => known.has(key)));
}

export function emissionFor(
  selected: Iterable<string>,
  echo: string | null,
): { keys: string[]; echo: string } | null {
  const keys = [...selected].sort();
  const signature = keys.join("\n");
  if (signature === echo) return null;
  return { keys, echo: signature };
}

// Null for our own echo; only a real adoption may trigger the wildcard rewrite.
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
