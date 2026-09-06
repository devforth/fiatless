// Dates a custom component renders itself, i.e. everything that does not go
// through AdminForth's own ValueRenderer.

/**
 * The month is spelled, never numbered: "9/2/2026" is 2 September to half the
 * world and 9 February to the other half, and an operator reading a chain
 * history should not have to guess which console they are looking at. The year
 * is included because these are block times, routinely months old, where a
 * bare "26 Mar" is ambiguous across years.
 *
 * The locale is pinned rather than taken from the browser for the same reason
 * index.ts pins `datesFormat: "DD MMM YYYY"`: the two must agree, or the same
 * instant reads differently in the balances panel and in the list beneath it.
 * "en-GB" is the day-first, short-month spelling of that format.
 *
 * The instant is rendered in the viewer's own zone, matching AdminForth
 * (`dayjs.utc(date).local().format(...)` in spa/src/components/
 * ValueRenderer.vue). The formatter is built per call for that reason — one
 * cached at import time would freeze the zone it was constructed in.
 *
 * Anything unparseable — null, undefined, empty, a malformed timestamp —
 * formats as the empty string, so a caller can hide the field rather than
 * print "Invalid Date" where a date should be. One check covers all of them:
 * `new Date("null")`, `new Date("undefined")` and `new Date("")` are each an
 * Invalid Date, so an explicit null branch above this would never run.
 */
export function formatConsoleDateTime(value: unknown): string {
  const at = new Date(String(value));
  if (Number.isNaN(at.getTime())) return "";
  return new Intl.DateTimeFormat("en-GB", {
    day: "2-digit",
    month: "short",
    year: "numeric",
    hour: "2-digit",
    minute: "2-digit",
    hour12: false,
  }).format(at);
}
