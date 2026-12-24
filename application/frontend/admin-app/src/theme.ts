// Keys are spelled exactly as AdminForth's styles.js spells them, vendor typos included; nothing here is type-checked.
// Resolver traps: an `opacity:` alias is composited rgba, and an alias to a later-defined token stays unresolved.

// The S palette: the sunken, loud, faint and selected steps fold onto S values.
export const CANVAS = {
  sunken: "#0B1015",
  shell: "#0B1015",
  base: "#0E1318",
  raised: "#151C23",
  overlay: "#1C242D",

  border: "#212B35",
  borderStrong: "#2C3742",
  borderLoud: "#2C3742",
  // Field edges and the ring of a step to do.
  fieldEdge: "#6B7785",

  primaryText: "#E9EEF4",
  secondaryText: "#9AA7B4",
  tertiaryText: "#9AA7B4",

  // Interactive only (links, focus, the primary button), never data.
  interactive: "#6BA6FF",
  interactiveLoud: "#7FB3FF",
  // The S row line, one step under the secondary edge, so a field edge on a picked row keeps 3:1.
  selected: "#212B35",

  // State: always inside a labelled pill, never hue alone.
  settled: "#5DD6A0",
  attention: "#F2B45C",
  failure: "#FF8A80",
} as const;

// Chain identity only, never a status: Solana and Tron sit next to the settled and failure hues.
// Always shown with the chain's mark and name, so these may fail 3:1.
export const CHAIN_HUES = {
  bitcoin: "#F7931A",
  ethereum: "#8FA2F5",
  solana: "#19E3A0",
  tron: "#FF5C5C",
  xrpl: "#3BC2F0",
  bsc: "#F0B90B",
} as const;

export const PILLS = {
  positive: { fill: "#16302A", edge: "#27543F", text: "#5DD6A0" },
  warning: { fill: "#3A2E17", edge: "#5C4620", text: "#F2B45C" },
  negative: { fill: "#3A1C1A", edge: "#6B3330", text: "#FF8A80" },
  neutral: { fill: "#1C242D", edge: "#2C3742", text: "#9AA7B4" },
} as const;

// Derived from each token's name (family) and vendor value (luminance step); deliberate departures go in *_DECISIONS.
const DARK_TOKENS: Record<string, string[]> = {
  "#1C242D": [
    "darkSecondaryLighten",
    "darkListSkeletLoader",
    "darkListTableHeading",
    "darkListTablePaginationBackgoroundHover",
    "darkListTablePaginationFocusRing",
    "darkListViewButtonBackgroundHover",
    "darkListViewButtonFocusRing",
    "darkShowViewButtonBackgroundHover",
    "darkShowViewButtonFocusRing",
    "darkCreateViewButtonBackgroundHover",
    "darkCreateViewButtonFocusRing",
    "darkEditViewButtonBackgroundHover",
    "darkEditViewButtonFocusRing",
    "darkLoginViewBackground",
    "darkButtonGroupFocusRing",
    "darkButtonGroupBackgroundHover",
    "darkDropdownButtonsBackground",
    "darkDropdownOptionsBackground",
    "darkDropdownMultipleSelectIconFocusBackground",
    "darkCheckboxBgUnchecked",
    "darkInputBackground",
    "darkInputHover",
    "darkInputFocusRing",
    "darkDatePickerButtonBackground",
    "darkDatePickerCalendarBackground",
    "darkDatePickerCalendarArrowButtonBackground",
    "darkTooltipBackground",
    "darkVerticalTabsBackgroundHover",
    "darkDialogBackgorund",
    "darkTableHeadingBackground",
    "darkUnactivePaginationButtonHoverBackground",
    "darkProgressBarUnfilledColor",
    "darkSkeletonBackgroundColor",
    "darkAcceptModalBackground",
    "darkAcceptModalCancelButtonBackgroundHover",
    "darkRangePickerButtonBackgroundHover",
    "darkRangePickerFocusRing",
    "darkRangePickerInputBackground",
    "darkFiltersClearAllButtonBackgroundHover",
    "darkFiltersClearAllButtonFocus",
    "darkThreeDotsMenuIconBackgroundHover",
    "darkThreeDotsMenuBodyBackground",
    "darkToastCloseIconBackgroundHover",
    "darkCardBackgroundHover",
  ],
  "#E9EEF4": [
    "darkListTablePaginationTextHover",
    "darkListViewButtonTextHover",
    "darkShowViewButtonTextHover",
    "darkCreateViewButtonTextHover",
    "darkCreateViewSaveButtonTextHover",
    "darkEditViewButtonTextHover",
    "darkEditViewSaveButtonTextHover",
    "darkLoginViewTextColor",
    "darkLoginViewSubTextColor",
    "darkDropdownButtonsText",
    "darkTextLabel",
    "darkToggleCircleActive",
    "darkInputText",
    "darkInputTextHover",
    "darkDatePickerButtonText",
    "darkDatePickerCalendarMainText",
    "darkDatePickerCalendarDateButtonText",
    "darkDatePickerCalendarDateActiveButtonText",
    "darkTooltipText",
    "darkVerticalTabsTextHover",
    "darkDialogHeaderText",
    "darkDialogCloseButtonHover",
    "darkTablePaginationNumeration",
    "darkTablePaginationInputText",
    "darkUnactivePaginationButtonHoverText",
    "darkAcceptModalCloseIconHover",
    "darkAcceptModalWarningIcon",
    "darkAcceptModalConfirmButtonText",
    "darkAcceptModalCancelButtonTextHover",
    "darkBreadcrumbsHomepageTextHover",
    "darkRangePickerButtonTextHover",
    "darkRangePickerInputText",
    "darkFiltersCloseIconHover",
    "darkFiltersClearAllButtonTextHover",
    "darkThreeDotsMenuIconDotsHover",
    "darkThreeDotsMenuBodyTextHover",
    "darkToastCloseIconHover",
    "darkCardTitle",
    "darkUserMenuText",
    "darkUserMenuItemText",
    "darkUserMenuItemTextHover",
  ],
  "#9AA7B4": [
    "darkNavbarText",
    "darkSidebarText",
    "darkListTableHeadingText",
    "darkListTableText",
    "darkListTablePaginationText",
    "darkListTablePaginationCurrentPageText",
    "darkListTablePaginationHelpText",
    "darkListViewButtonText",
    "darkShowTableHeadingText",
    "darkShowTableUnderHeadingText",
    "darkShowTableBodyText",
    "darkShowViewButtonText",
    "darkCreateViewButtonText",
    "darkEditViewButtonText",
    "darkLoginViewPromptText",
    "darkButtonGroupText",
    "darkDropdownButtonsPlaceholderText",
    "darkInputPlaceholderText",
    "darkDatePickerPlaceHolder",
    "darkDatePickerCalendarDaysOfWeekText",
    "darkVerticalTabsText",
    "darkVerticalTabsSlotText",
    "darkDialogBodyText",
    "darkDropzoneText",
    "darkTableHeadingText",
    "darkTableText",
    "darkTablePaginationText",
    "darkUnactivePaginationButtonText",
    "darkAcceptModalText",
    "darkAcceptModalCancelButtonText",
    "darkBreadcrumbsHomepageText",
    "darkBreadcrumbsText",
    "darkRangePickerButtonText",
    "darkRangePickerInputPlaceholder",
    "darkFiltersHeaderText",
    "darkFiltersClearAllButtonText",
    "darkThreeDotsMenuBodyText",
    "darkToastText",
    "darkCardDescription",
    // Icons: S has one muted grey.
    "darkDropdownMultipleSelectIcon",
    "darkDropdownMultipleSelectIconHover",
    "darkDropdownMultipleSelectIconFocus",
    "darkInputIconColor",
    "darkRequiredIconColor",
    "darkDatePickerIcon",
    "darkDialogCloseButton",
    "darkDropzoneIcon",
    "darkProgressBarText",
    "darkSkeletonIconColor",
    "darkAcceptModalCloseIcon",
    "darkBreadcrumbsArrowIcon",
    "darkFiltersCloseIcon",
    "darkThreeDotsMenuIconDots",
    "darkThreeDotsMenuIconFocus",
    "darkToastCloseIcon",
    "darkToastCloseIconFocusRing",
  ],
  "#151C23": [
    "darkSecondary",
    "darkSidebar",
    "darkForm",
    "darkListTable",
    "darkListTableRowHover",
    "darkListTablePaginationBackgoround",
    "darkListViewButtonBackground",
    "darkShowViewButtonBackground",
    "darkCreateViewButtonBackground",
    "darkEditViewButtonBackground",
    "darkLoginViewPromptBackground",
    "darkButtonGroupBackground",
    "darkToggleBgUnactive",
    "darkVerticalTabsBackground",
    "darkDropzoneBackground",
    "darkTableEvenBackground",
    "darkTablePaginationInputBackground",
    "darkUnactivePaginationButtonBackground",
    "darkAcceptModalCancelButtonBackground",
    "darkAcceptModalCancelButtonFocus",
    "darkRangePickerButtonBackground",
    "darkFiltersBackgroung",
    "darkFiltersClearAllButtonBackground",
    "darkThreeDotsMenuIconBackground",
    "darkToastBackground",
    "darkToastCloseIconBackground",
    "darkCardBackground",
  ],
  "#2C3742": [
    "darkListBorder",
    "darkListTablePaginationBorder",
    "darkListViewButtonBorder",
    "darkShowViewButtonBorder",
    "darkCreateViewButtonBorder",
    "darkEditViewButtonBorder",
    "darkButtonGroupBorder",
    "darkDropdownButtonsBorder",
    "darkInputBorder",
    "darkDatePickerButtonBorder",
    "darkDialogBreakLine",
    "darkDropzoneBorder",
    "darkAcceptModalCancelButtonBorder",
    "darkRangePickerButtonBorder",
    "darkRangePickerInputBorder",
    "darkFiltersClearAllButtonBorder",
    "darkThreeDotsMenuIconBackgroundBorder",
    "darkCardBorder",
    // Hover on a #1C242D surface takes the S secondary button's hover step.
    "darkDropdownOptionsHoverBackground",
    "darkDatePickerCalendarArrowButtonBackgroundHover",
    "darkDatePickerCalendarDateButtonBackgroundHover",
    "darkDialogCloseButtonHoverBackground",
    "darkDropzoneBackgroundHover",
    "darkAcceptModalCloseIconHoverBackground",
    "darkFiltersCloseIconHoverBackground",
    "darkThreeDotsMenuBodyBackgroundHover",
    "darkDatePickerCalendarArrowButtonFocusRing",
    "darkDropzoneBorderHover",
  ],
  "#0E1318": ["darkHtml", "darkNavbar", "darkList", "darkTableBackground", "darkTableOddBackground"],
  "#212B35": [
    "darkFormBorder",
    "darkShowTableBodyBorder",
    "darkTableBorder",
    "darkTablePaginationInputBorder",
    "darkUnactivePaginationButtonBorder",
  ],
  "#6B7785": ["darkNavbarBorder"],
};

const DARK_DECISIONS: Record<string, string> = {
  darkPrimary: CANVAS.interactive,
  // Not `alias:darkPrimary inverse`: that resolves to pure black.
  darkPrimaryContrast: CANVAS.shell,
  darkButtonsText: CANVAS.shell,
  darkButtonsHover: CANVAS.interactiveLoud,
  // The top bar's icons and links: S has two text colours.
  darkNavbarIcons: CANVAS.secondaryText,
  darkNavbarTextHover: CANVAS.primaryText,
  darkNavbarTextActive: CANVAS.primaryText,
  // The menu badge is the amber pill: a count that needs a person.
  darkAnnouncementBG: PILLS.warning.fill,
  darkAnnouncementText: PILLS.warning.text,
  // AdminForth 4's secondary buttons ink; its default, darkSecondary's inverse, is pure white.
  darkSecondaryContrast: CANVAS.primaryText,

  darkSidebar: CANVAS.shell,
  darkNavbar: CANVAS.base,
  darkSidebarBorder: CANVAS.border,
  darkSidebarDevider: CANVAS.border,
  // The vendor default is a light-mode #e5e7eb left in the dark map.
  darkNavbarBorder: CANVAS.border,
  darkSidebarText: CANVAS.secondaryText,
  darkSidebarTextHover: CANVAS.primaryText,
  darkSidebarTextActive: CANVAS.primaryText,
  darkSidebarHeading: CANVAS.secondaryText,
  // No blue in the menu: the current and hovered entry go light on the raised fill.
  darkSidebarIcons: CANVAS.secondaryText,
  darkSidebarIconsHover: CANVAS.primaryText,
  darkSidebarItemHover: CANVAS.raised,
  darkSidebarItemActive: CANVAS.raised,

  // The derivation would put the hover on the table's own step, where it is invisible.
  darkListTableRowHover: CANVAS.overlay,
  darkListTablePaginationCurrentPageText: CANVAS.primaryText,

  darkInputBorder: CANVAS.fieldEdge,
  darkDropdownButtonsBorder: CANVAS.fieldEdge,
  darkRangePickerInputBorder: CANVAS.fieldEdge,
  darkDatePickerButtonBorder: CANVAS.fieldEdge,
  darkInputBorderHover: CANVAS.tertiaryText,
  darkInputFocusBorder: CANVAS.interactiveLoud,
  darkFocusRing: CANVAS.interactiveLoud,
  darkInputErrorColor: CANVAS.failure,
  darkRequiredIconColor: CANVAS.failure,

  darkDropdownPicked: CANVAS.selected,
  darkDatePickerCalendarDateActiveButtonBackground: CANVAS.interactive,
  darkDatePickerCalendarDateActiveButtonText: CANVAS.shell,
  darkDropzoneBackgroundDragging: CANVAS.selected,
  darkDropzoneBorderDragging: CANVAS.interactive,

  // Destructive confirm wears the negative pill, not a red fill: white on #FF5C5C is 2.4:1 and it is Tron's hue.
  darkAcceptModalConfirmButtonBackground: PILLS.negative.fill,
  darkAcceptModalConfirmButtonBackgroundHover: "#4A2320",
  darkAcceptModalConfirmButtonFocus: "#4A2320",
  darkAcceptModalConfirmButtonText: PILLS.negative.text,
  darkAcceptModalWarningIcon: PILLS.negative.text,

  // Save is AdminForth 4's primary button: its text is the primary button's.
  darkCreateViewSaveButtonText: "alias:darkButtonsText",
  darkCreateViewSaveButtonTextHover: "alias:darkButtonsText",
  darkEditViewSaveButtonText: "alias:darkButtonsText",
  darkEditViewSaveButtonTextHover: "alias:darkButtonsText",

  // The one light token the dark console reads: AdminForth's Select sets it on its open list with no dark: twin.
  lightDropdownButtonsText: "#111A22",
};

// Classes for custom/*.vue (text-consoleTextDim…), named outside dark*/light* so vendor upgrades cannot collide.
const CONSOLE_NAMESPACE: Record<string, string> = {
  consolePage: CANVAS.base,
  consoleShell: CANVAS.shell,
  consoleSurface: CANVAS.raised,
  consoleRaised: CANVAS.overlay,

  consoleLine: CANVAS.border,
  consoleLineStrong: CANVAS.borderStrong,
  consoleLineLoud: CANVAS.borderLoud,
  consoleFieldEdge: CANVAS.fieldEdge,

  consoleText: CANVAS.primaryText,
  consoleTextDim: CANVAS.secondaryText,
  consoleTextFaint: CANVAS.tertiaryText,

  consoleLink: CANVAS.interactive,
  consoleLinkLoud: CANVAS.interactiveLoud,
  consoleTodoRing: CANVAS.fieldEdge,

  consolePositive: CANVAS.settled,
  consoleWarning: CANVAS.attention,
  consoleNegative: CANVAS.failure,

  pillPositiveFill: PILLS.positive.fill,
  pillPositiveEdge: PILLS.positive.edge,
  pillPositiveText: PILLS.positive.text,
  pillWarningFill: PILLS.warning.fill,
  pillWarningEdge: PILLS.warning.edge,
  pillWarningText: PILLS.warning.text,
  pillNegativeFill: PILLS.negative.fill,
  pillNegativeEdge: PILLS.negative.edge,
  pillNegativeText: PILLS.negative.text,
  pillNeutralFill: PILLS.neutral.fill,
  pillNeutralEdge: PILLS.neutral.edge,
  pillNeutralText: PILLS.neutral.text,

  chainBitcoin: CHAIN_HUES.bitcoin,
  chainEthereum: CHAIN_HUES.ethereum,
  chainSolana: CHAIN_HUES.solana,
  chainTron: CHAIN_HUES.tron,
  chainXrpl: CHAIN_HUES.xrpl,
  chainBsc: CHAIN_HUES.bsc,
};

// AdminForth 4 moved these off Primary and the list colours to its own greys; pinned to their 3.29 values so nothing moves.
const PINNED_FROM_3_29: Record<string, string> = {
  darkFormHeading: "alias:darkListTableHeading",
  darkFormFieldTextColor: "alias:darkListTableText",
  darkShowTableHeadingBackground: "alias:darkFormHeading",
  darkShowTableUnderHeadingBackground: "alias:darkFormHeading",
  darkButtonsBackground: "alias:darkPrimary",
  darkButtonsBorder: "alias:darkPrimary",
  darkButtonsHover: "alias:darkPrimary lighten",
  darkButtonsBorderHover: "alias:darkPrimary",
  darkButtonFocusRing: "alias:darkPrimary opacity:0.6",
  darkButtonGroupTextHover: "alias:darkButtonGroupText",
  darkButtonGroupActiveBackground: "alias:darkPrimary",
  darkButtonGroupActiveText: "alias:darkPrimaryContrast",
  darkButtonGroupActiveFocusRing: "alias:darkPrimary opacity:0.6",
  darkDropdownOptionsText: "alias:darkListTableText",
  darkDropdownMultipleSelectBackground: "alias:darkPrimaryOpacity",
  darkDropdownMultipleSelectText: "alias:darkPrimary",
  darkCheckboxIconColor: "alias:darkPrimaryContrast lighten",
  darkCheckboxBorderColor: "alias:darkListTableText",
  darkToggleBgActive: "alias:darkPrimary darken",
  darkToggleCircleUnactive: "alias:darkPrimary",
  darkToggleRing: "alias:darkPrimary lighten",
  darkToggleText: "alias:darkPrimaryContrast lighten",
  darkToggleBorderUnactive: "alias:darkPrimary lighten",
  darkToggleBorderActive: "alias:darkPrimary darken",
  darkDatePickerCalendarMainText: "#FFFFFF",
  darkVerticalTabsTextActive: "alias:darkPrimaryContrast",
  darkVerticalTabsBackgroundActive: "alias:darkPrimary",
  darkActivePaginationButtonBackground: "alias:darkPrimary",
  darkActivePaginationButtonText: "alias:darkPrimaryContrast",
  darkUserMenuBackground: "alias:darkSidebar",
  darkUserMenuBorder: "alias:darkSidebarDevider",
  darkUserMenuItemBackground: "alias:darkSidebar",
  darkUserMenuItemBackgroundHover: "alias:darkSidebarItemHover",
};

// AdminForth 4's status tokens (badges, toasts, alerts) take the console's own state hues.
const STATUS_DECISIONS: Record<string, string> = {
  darkSuccess: CANVAS.settled,
  darkSuccessSoft: PILLS.positive.fill,
  darkSuccessBorder: PILLS.positive.edge,
  darkWarning: CANVAS.attention,
  darkWarningSoft: PILLS.warning.fill,
  darkWarningBorder: PILLS.warning.edge,
  darkDanger: CANVAS.failure,
  darkDangerSoft: PILLS.negative.fill,
  darkDangerBorder: PILLS.negative.edge,
  // The S drawer scrim: the shell colour at 72%.
  darkScrim: "rgba(11, 16, 21, 0.72)",
  // Pure black in 3.29 (the primary's inverse): the console's dark ink on blue, and readable toggle labels.
  darkButtonGroupActiveText: CANVAS.shell,
  darkVerticalTabsTextActive: CANVAS.shell,
  darkActivePaginationButtonText: CANVAS.shell,
  darkCheckboxIconColor: CANVAS.shell,
  darkToggleText: CANVAS.primaryText,
};

export const CONSOLE_COLORS: Record<string, string> = (() => {
  const flat: Record<string, string> = {};
  for (const [value, names] of Object.entries(DARK_TOKENS)) {
    for (const name of names) flat[name] = value;
  }
  const all = {
    ...flat,
    ...PINNED_FROM_3_29,
    ...STATUS_DECISIONS,
    ...DARK_DECISIONS,
    ...CONSOLE_NAMESPACE,
  };
  // AdminForth's transformObject strips "Main" from every key, so such a token can never be set; drop it rather than look set.
  for (const name of Object.keys(all)) {
    if (name.includes("Main")) delete all[name];
  }
  return all;
})();

// Spliced into the SPA's tailwind theme.extend, so any Tailwind key works; values are strings but the font stacks,
// and no key may contain "Main".
export const CONSOLE_STYLES = {
  colors: CONSOLE_COLORS,

  // No shadows: surfaces differ by luminance step alone. Every key the SPA uses is listed, since an unlisted one keeps Tailwind's default.
  boxShadow: {
    DEFAULT: "none",
    xs: "none",
    sm: "none",
    md: "none",
    lg: "none",
    xl: "none",
    "2xl": "none",
    inner: "none",
    listTableShadow: "none",
    darkListTableShadow: "none",
    resourseFormShadow: "none",
    darkResourseFormShadow: "none",
    // Secondary buttons and inputs; toasts, menus and dialogs.
    customLight: "none",
    headerShadow: "none",
    popover: "none",
    darkPopover: "none",
  },

  // Merged into AdminForth's own stacks index by index: each must be at least as long as the vendor's.
  fontFamily: {
    sans: ["ui-sans-serif", "system-ui", "-apple-system", "'Segoe UI'", "Roboto", "sans-serif"],
    mono: ["ui-monospace", "SFMono-Regular", "Menlo", "Consolas", "'Liberation Mono'", "monospace"],
  },

  // DEFAULT is Tailwind's `rounded`; `default` is AdminForth's own `rounded-default`, used by the generated views.
  // S: 8 for buttons, entries, chips and segments; 10 for cards.
  borderRadius: {
    DEFAULT: "4px",
    default: "8px",
    sm: "4px",
    md: "4px",
    lg: "8px",
    xl: "10px",
    "2xl": "10px",
  },

  // Sidebar.vue sizes the brand name with text-lightNavbarText-size, a key AdminForth never defines.
  fontSize: {
    "lightNavbarText-size": "14px",
  },
} as const;

type RGBA = { r: number; g: number; b: number; a: number };

function parse(color: string): RGBA {
  const value = color.trim();
  if (value.startsWith("#")) {
    const hex =
      value.length === 4
        ? value
            .slice(1)
            .split("")
            .map((c) => c + c)
            .join("")
        : value.slice(1);
    return {
      r: parseInt(hex.slice(0, 2), 16),
      g: parseInt(hex.slice(2, 4), 16),
      b: parseInt(hex.slice(4, 6), 16),
      a: 1,
    };
  }
  const parts = value.match(/[\d.]+/g);
  if (!parts || parts.length < 3) {
    throw new Error(`not a colour: ${color}`);
  }
  return {
    r: Number(parts[0]),
    g: Number(parts[1]),
    b: Number(parts[2]),
    a: parts.length > 3 ? Number(parts[3]) : 1,
  };
}

function luminance({ r, g, b }: RGBA): number {
  const channel = (v: number) => {
    const s = v / 255;
    return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
  };
  return 0.2126 * channel(r) + 0.7152 * channel(g) + 0.0722 * channel(b);
}

/** WCAG contrast after compositing translucent colours, as the browser does. */
export function contrastRatio(foreground: string, background: string, over?: string): number {
  const backdrop = over === undefined ? undefined : parse(over);
  const bg = flatten(parse(background), backdrop, "background");
  const fg = flatten(parse(foreground), bg, "foreground");
  const lighter = Math.max(luminance(fg), luminance(bg));
  const darker = Math.min(luminance(fg), luminance(bg));
  return (lighter + 0.05) / (darker + 0.05);
}

function flatten(color: RGBA, backdrop: RGBA | undefined, side: string): RGBA {
  if (color.a >= 1) {
    return color;
  }
  if (backdrop === undefined) {
    throw new Error(`a translucent ${side} needs the surface behind it named`);
  }
  return {
    r: color.r * color.a + backdrop.r * (1 - color.a),
    g: color.g * color.a + backdrop.g * (1 - color.a),
    b: color.b * color.a + backdrop.b * (1 - color.a),
    a: 1,
  };
}
