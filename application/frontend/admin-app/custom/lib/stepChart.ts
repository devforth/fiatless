// The S step chart's geometry: a step line on a zoomed axis whose ends are printed, on a 1000 x 184 box, a column a day,
// and the sentence a screen reader hears.

export const CHART_WIDTH = 1000;
export const CHART_HEIGHT = 184;
const TOP = 8;
const BOTTOM = 176;

export type StepChart = {
  line: string;
  /** The end dot's top in px, from the box's top. */
  dotTop: number;
  /** Each day's level in px from the box's top, for the dot of the day shown. */
  ys: number[];
  /** The axis's ends, printed beside the plot. */
  axis: { lo: number; hi: number };
  /** End against start, or null when the start is zero or under a tenth of the end. */
  change: { up: boolean; text: string } | null;
  label: string;
};

/** A round step at or above value: 1, 2, 2.5 or 5 times a power of ten. */
export function niceStep(value: number): number {
  if (!(value > 0)) return 0;
  const power = 10 ** Math.floor(Math.log10(value));
  for (const step of [1, 2, 2.5, 5]) if (step * power >= value * (1 - 1e-9)) return step * power;
  return 10 * power;
}

/** The axis's ends: round steps just around the lowest and highest values, never one point wide. */
export function axisBounds(values: number[]): { lo: number; hi: number } {
  const low = Math.min(...values);
  const high = Math.max(...values);
  const unit = niceStep((high - low) / 2 || Math.abs(high) * 0.05 || 1);
  const lo = Math.floor(low / unit) * unit;
  const hi = Math.ceil(high / unit) * unit;
  return { lo, hi: hi > lo ? hi : lo + unit };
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
 * amount in words ("about 16,460 dollars"), and scale how it is valued ("at each day's closing price").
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
  const axis = axisBounds(values);
  const last = values.length - 1;
  // Each day is a column, as its mark is: its level runs across it and steps at its edge.
  const x = (k: number) => round((k * CHART_WIDTH) / values.length);
  const y = (value: number) => round(TOP + (1 - (value - axis.lo) / (axis.hi - axis.lo)) * (BOTTOM - TOP));
  let line = `M0 ${y(values[0])} H${x(1)}`;
  for (let k = 1; k <= last; k += 1) line += ` V${y(values[k])} H${x(k + 1)}`;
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
    `Step line of ${what} at the end of each day, ${span}, ${scale}, on an axis from ${unit(axis.lo)} to ${unit(axis.hi)}. ` +
    `It starts at ${unit(first)}, is lowest at ${unit(values[low])} on ${dayText(days[low], false)} and ends at ${unit(end)}.`;
  return { line, dotTop: y(end), ys: values.map(y), axis, change, label };
}
