// Class names only (the values are theme.ts's pill* tokens), each a complete literal: Tailwind never generates concatenated classes.
// Hue never carries meaning alone: every tone goes on something that already says the word.

export type ConsoleTone = "positive" | "warning" | "negative" | "neutral";

export type ToneClasses = {
  pill: string;
  dot: string;
  text: string;
  rule: string;
};

export const TONES: Record<ConsoleTone, ToneClasses> = {
  positive: {
    pill: "border-pillPositiveEdge bg-pillPositiveFill text-pillPositiveText",
    dot: "bg-pillPositiveText",
    text: "text-consolePositive",
    rule: "border-l-[3px] border-consolePositive",
  },
  warning: {
    pill: "border-pillWarningEdge bg-pillWarningFill text-pillWarningText",
    dot: "bg-pillWarningText",
    text: "text-consoleWarning",
    rule: "border-l-[3px] border-consoleWarning",
  },
  negative: {
    pill: "border-pillNegativeEdge bg-pillNegativeFill text-pillNegativeText",
    dot: "bg-pillNegativeText",
    text: "text-consoleNegative",
    rule: "border-l-[3px] border-consoleNegative",
  },
  neutral: {
    pill: "border-pillNeutralEdge bg-pillNeutralFill text-pillNeutralText",
    dot: "bg-pillNeutralText",
    text: "text-consoleTextDim",
    rule: "border-l-[3px] border-consoleLineLoud",
  },
};

export function tone(name: unknown): ToneClasses {
  return TONES[name as ConsoleTone] ?? TONES.neutral;
}
