// The S step chart's geometry: a step line from a zero baseline on a 1000 x 184 box, and the sentence a screen reader hears.

export const CHART_WIDTH = 1000;
export const CHART_HEIGHT = 184;
const TOP = 8;
const BASE = 183;

export type StepChart = {
  line: string;
  area: string;
  /** The end dot's top in px, from the box's top. */
  dotTop: number;
  /** End against start, or null when the start is zero or under a tenth of the end. */
  change: { up: boolean; text: string } | null;
  label: string;
};

/** The axis top: the smallest 1, 2 or 5 times a power of ten at or above the largest value. */
export function axisTop(max: number): number {
  if (!(max > 0)) return 1;
  const power = 10 ** Math.floor(Math.log10(max));
  for (const step of [1, 2, 5, 10]) if (step * power >= max) return step * power;
  return 10 * power;
}

const round = (value: number) => Number(value.toFixed(2));

const dayText = (day: string, withYear: boolean) =>
  new Intl.DateTimeFormat("en-GB", {
    day: "numeric",
    month: "long",
    ...(withYear ? { year: "numeric" } : {}),
    timeZone: "UTC",
  }).format(new Date(`${day}T00:00:00Z`));

/**
 * values[k] is the amount at the end of days[k], oldest first. what names the series ("the treasury"), unit says an
 * amount in words ("about 16,460 dollars"), and scale how it is valued ("at today's mainnet prices").
 */
export function stepChart(
  values: number[],
  days: string[],
  what: string,
  unit: (value: number) => string,
  scale: string,
): StepChart | null {
  if (values.length === 0 || values.length !== days.length || values.some((value) => !Number.isFinite(value)))
    return null;
  const top = axisTop(Math.max(...values));
  const last = values.length - 1;
  const x = (k: number) => round(last === 0 ? CHART_WIDTH : (k * CHART_WIDTH) / last);
  const y = (value: number) => round(BASE - (Math.max(value, 0) / top) * (BASE - TOP));
  let line = `M0 ${y(values[0])}`;
  for (let k = 1; k <= last; k += 1) line += ` H${x(k)} V${y(values[k])}`;
  if (last === 0) line += ` H${CHART_WIDTH}`;
  const low = values.indexOf(Math.min(...values));
  const first = values[0];
  const end = values[last];
  // No percentage of nothing, nor of nearly nothing: past ten times the start the chip goes.
  const change =
    first > 0 && end <= 10 * first
      ? { up: end >= first, text: `${Math.abs(((end - first) / first) * 100).toFixed(1)}%` }
      : null;
  const span = last === 0 ? dayText(days[0], true) : `${dayText(days[0], false)} to ${dayText(days[last], true)}`;
  const label =
    `Step line of ${what} at the end of each day, ${span}, ${scale}, on an axis from 0. ` +
    `It starts at ${unit(first)}, is lowest at ${unit(values[low])} on ${dayText(days[low], false)} and ends at ${unit(end)}.`;
  return { line, area: `${line} V${BASE} H0 Z`, dotTop: y(end), change, label };
}
