// A door's body as the backend will read it. Its own module: fiatless.ts and assets.ts import each other.

export type Field = (value: unknown) => boolean;
export const isText: Field = (value) => typeof value === "string";
export const isFlag: Field = (value) => typeof value === "boolean";
export const isWhole: Field = (value) => Number.isSafeInteger(value);
// A Go pointer field: JSON null leaves it unset.
export const orNull =
  (field: Field): Field =>
  (value) =>
    value === null || field(value);

export type Command = { ok: true; value: Record<string, unknown> } | { ok: false; error: string };

// Go matches member names whatever their case and keeps the last, so a variant would be audited as one value and
// applied as another: only these names, each of its type, are audited and forwarded.
export function exactCommand(body: unknown, fields: Readonly<Record<string, Field>>): Command {
  const refused = {
    ok: false as const,
    error: `This request takes a JSON object of ${Object.keys(fields).join(", ")}`,
  };
  if (body === null || typeof body !== "object" || Array.isArray(body)) return refused;
  for (const [name, value] of Object.entries(body)) {
    if (!Object.hasOwn(fields, name) || !fields[name](value)) return refused;
  }
  return { ok: true, value: { ...body } };
}
