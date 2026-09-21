// The console's four tones, and the classes that draw them.
//
// One vocabulary, used by every pill, chip and callout in custom/. Before
// this, each panel picked its own Tailwind greens and reds, which is how
// `bg-green-100 text-green-800` and `bg-green-900 text-green-100` came to mean
// the same thing on two screens.
//
// The values behind these class names live in theme.ts's `pill*` tokens, which
// theme.test.ts checks for contrast. This file cannot import them — custom/ is
// copied into the SPA and compiled there, while theme.ts runs in Node — so it
// names the classes and nothing else. Every class is a complete literal
// because Tailwind scans for literals: a class assembled by concatenation is
// never generated.
//
// THE RULE THE TONES EXIST TO KEEP: hue never carries meaning alone. Every
// tone here is applied to something that already says the word. A pill with no
// label is not a use of this file.

export type ConsoleTone = "positive" | "warning" | "negative" | "neutral";

export type ToneClasses = {
  /** The pill itself: fill, edge, word. */
  pill: string;
  /** The 5px dot that leads the word. Omitted on a mode pill, deliberately. */
  dot: string;
  /** Just the word's colour, for text that is not inside a pill. */
  text: string;
  /** A 3px left rule, the one non-flat device the canvas permits. */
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

/** The classes for one tone, with an unknown value falling to neutral. */
export function tone(name: unknown): ToneClasses {
  return TONES[name as ConsoleTone] ?? TONES.neutral;
}
