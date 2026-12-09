const FORMAT = {
  day: "2-digit",
  month: "short",
  year: "numeric",
  hour: "2-digit",
  minute: "2-digit",
  hour12: false,
} as const;

// Pinned to en-GB to match index.ts's datesFormat, in the viewer's zone like AdminForth's ValueRenderer.
// Built per call: a formatter cached at import would freeze the zone. Anything unparseable formats as "".
export function formatConsoleDateTime(value: unknown): string {
  const at = new Date(String(value));
  if (Number.isNaN(at.getTime())) return "";
  return new Intl.DateTimeFormat("en-GB", FORMAT).format(at);
}

// The S ledger writes a moment in UTC and says so ("21 Nov 2026, 11:50 UTC"), as its day filters count UTC days.
export function formatConsoleUtc(value: unknown): string {
  const at = new Date(String(value));
  if (Number.isNaN(at.getTime())) return "";
  return `${new Intl.DateTimeFormat("en-GB", { ...FORMAT, timeZone: "UTC" }).format(at)} UTC`;
}
