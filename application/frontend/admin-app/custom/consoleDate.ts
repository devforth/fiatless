// Pinned to en-GB to match index.ts's datesFormat, in the viewer's zone like AdminForth's ValueRenderer.
// Built per call: a formatter cached at import would freeze the zone. Anything unparseable formats as "".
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
