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

// Everything the console paints beyond the S palette and the chain hues, with why.
export const OFF_PALETTE: Readonly<Record<string, string>> = {
  "#6ba6ff33": "a picked multi-select chip: the action blue at 20%",
  "#6ba6ff99": "a focused AdminForth button's ring: the action blue at 60%",
  "#16302a": "the positive pill and toast fill (AdminForth toasts; pills on screens later waves rebuild)",
  "#27543f": "the positive pill and toast edge",
  "#5c4620": "the warning pill and toast edge",
  "#3a1c1a": "the negative pill, toast and destructive confirm fill",
  "#6b3330": "the negative pill and toast edge",
  "#4a2320": "the destructive confirm under the pointer or focus",
  "#5685cc": "an afcl Toggle's track when on (the network page's sweep toggles)",
  "#80c7ff": "an afcl Toggle's ring",
  "#0b1015b8": "the dialog scrim: the shell colour at 72%",
};

export const PILLS = {
  positive: { fill: "#16302A", edge: "#27543F", text: "#5DD6A0" },
  warning: { fill: "#3A2E17", edge: "#5C4620", text: "#F2B45C" },
  negative: { fill: "#3A1C1A", edge: "#6B3330", text: "#FF8A80" },
  neutral: { fill: "#1C242D", edge: "#2C3742", text: "#9AA7B4" },
} as const;

export const CANVAS_LIGHT = {
  base: "#FFFFFF",
  raised: "#F2F5F8",
  border: "#DDE3EA",
  borderStrong: "#C6CFD9",
  fieldEdge: "#7A8896",
  primaryText: "#111A22",
  secondaryText: "#44525F",
  tertiaryText: "#5A6773",
  interactive: "#1A56DB",
  interactiveLoud: "#1546B0",
  selected: "#E4EDFB",
  failure: "#C0362F",
  failureLoud: "#A32B25",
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

const LIGHT_TOKENS: Record<string, string[]> = {
  "#FFFFFF": [
    "lightHtml",
    "lightSecondary",
    "lightNavbar",
    "lightSidebar",
    "lightForm",
    "lightList",
    "lightListTable",
    "lightListTableRowHover",
    "lightListTablePaginationBackgoround",
    "lightListViewButtonBackground",
    "lightShowViewButtonBackground",
    "lightCreateViewButtonBackground",
    "lightEditViewButtonBackground",
    "lightLoginViewBackground",
    "lightLoginViewPromptBackground",
    "lightButtonGroupBackground",
    "lightDropdownButtonsBackground",
    "lightDropdownOptionsBackground",
    "lightInputBackground",
    "lightDatePickerButtonBackground",
    "lightDatePickerCalendarBackground",
    "lightDatePickerCalendarArrowButtonBackground",
    "lightTooltipBackground",
    "lightVerticalTabsBackground",
    "lightDialogBackgorund",
    "lightDropzoneBackground",
    "lightTableBackground",
    "lightTableHeadingBackground",
    "lightTableEvenBackground",
    "lightTableOddBackground",
    "lightTablePaginationInputBackground",
    "lightUnactivePaginationButtonBackground",
    "lightAcceptModalBackground",
    "lightAcceptModalCancelButtonBackground",
    "lightRangePickerButtonBackground",
    "lightRangePickerInputBackground",
    "lightFiltersBackgroung",
    "lightFiltersClearAllButtonBackground",
    "lightThreeDotsMenuIconBackground",
    "lightThreeDotsMenuBodyBackground",
    "lightToastBackground",
    "lightToastCloseIconBackground",
    "lightCardBackground",
    "lightUserMenuBackground",
  ],
  "#111A22": [
    "lightNavbarText",
    "lightListTablePaginationText",
    "lightListViewButtonText",
    "lightShowViewButtonText",
    "lightCreateViewButtonText",
    "lightEditViewButtonText",
    "lightLoginViewTextColor",
    "lightButtonGroupText",
    "lightDropdownOptionsText",
    "lightTextLabel",
    "lightToggleText",
    "lightInputText",
    "lightDatePickerButtonText",
    "lightDatePickerCalendarText",
    "lightDatePickerCalendarDateButtonText",
    "lightDatePickerCalendarDateActiveButtonText",
    "lightTooltipText",
    "lightDialogHeaderText",
    "lightDialogCloseButtonHover",
    "lightTablePaginationNumeration",
    "lightTablePaginationInputText",
    "lightSkeletonIconColor",
    "lightAcceptModalCloseIconHover",
    "lightAcceptModalConfirmButtonText",
    "lightAcceptModalCancelButtonText",
    "lightRangePickerButtonText",
    "lightRangePickerInputText",
    "lightFiltersCloseIconHover",
    "lightFiltersClearAllButtonText",
    "lightThreeDotsMenuIconDots",
    "lightThreeDotsMenuBodyText",
    "lightThreeDotsMenuBodyTextHover",
    "lightToastCloseIconHover",
    "lightToastCloseIconFocusRing",
    "lightUserMenuText",
    "lightUserMenuItemText",
    "lightUserMenuItemTextHover",
  ],
  "#F2F5F8": [
    "lightSecondaryDarken",
    "lightListTableHeading",
    "lightListTablePaginationBackgoroundHover",
    "lightListTablePaginationFocusRing",
    "lightListViewButtonBackgroundHover",
    "lightListViewButtonFocusRing",
    "lightShowViewButtonBackgroundHover",
    "lightShowViewButtonFocusRing",
    "lightCreateViewButtonBackgroundHover",
    "lightCreateViewButtonFocusRing",
    "lightEditViewButtonBackgroundHover",
    "lightEditViewButtonFocusRing",
    "lightButtonGroupFocusRing",
    "lightButtonGroupBackgroundHover",
    "lightDropdownOptionsHoverBackground",
    "lightDropdownPicked",
    "lightDropdownMultipleSelectIconFocusBackground",
    "lightInputBackgroundHover",
    "lightInputFocusRing",
    "lightDatePickerCalendarArrowButtonBackgroundHover",
    "lightDatePickerCalendarDateButtonBackgroundHover",
    "lightVerticalTabsBackgroundHover",
    "lightDropzoneBackgroundHover",
    "lightUnactivePaginationButtonHoverBackground",
    "lightAcceptModalCancelButtonBackgroundHover",
    "lightAcceptModalCancelButtonFocus",
    "lightRangePickerButtonBackgroundHover",
    "lightRangePickerFocusRing",
    "lightFiltersClearAllButtonBackgroundHover",
    "lightFiltersClearAllButtonFocus",
    "lightThreeDotsMenuIconBackgroundHover",
    "lightThreeDotsMenuBodyBackgroundHover",
    "lightToastCloseIconBackgroundHover",
    "lightCardBackgroundHover",
  ],
  "#5A6773": [
    "lightSidebarText",
    "lightListTableHeadingText",
    "lightListTablePaginationCurrentPageText",
    "lightListTablePaginationHelpText",
    "lightShowTableHeadingText",
    "lightShowTableUnderHeadingText",
    "lightLoginViewPromptText",
    "lightDropdownMultipleSelectIcon",
    "lightDropdownMultipleSelectIconHover",
    "lightDropdownMultipleSelectIconFocus",
    "lightInputIconColor",
    "lightRequiredIconColor",
    "lightDatePickerIcon",
    "lightVerticalTabsTextHover",
    "lightDialogCloseButton",
    "lightDialogBodyText",
    "lightDropzoneIcon",
    "lightTableHeadingText",
    "lightUnactivePaginationButtonHoverText",
    "lightAcceptModalCloseIcon",
    "lightAcceptModalWarningIcon",
    "lightBreadcrumbsHomepageText",
    "lightBreadcrumbsArrowIcon",
    "lightFiltersCloseIcon",
    "lightThreeDotsMenuIconFocus",
    "lightToastCloseIcon",
    "lightCardTitle",
  ],
  "#8C9AA8": [
    "lightNavbarBorder",
    "lightListTablePaginationBorder",
    "lightListViewButtonBorder",
    "lightShowTableBodyBorder",
    "lightShowViewButtonBorder",
    "lightCreateViewButtonBorder",
    "lightEditViewButtonBorder",
    "lightButtonGroupBorder",
    "lightDropownButtonsBorder",
    "lightInputBorder",
    "lightDatePickerButtonBorder",
    "lightDialogBreakLine",
    "lightDropzoneBorder",
    "lightDropzoneBorderHover",
    "lightTableBorder",
    "lightTablePaginationInputBorder",
    "lightUnactivePaginationButtonBorder",
    "lightAcceptModalCancelButtonBorder",
    "lightRangePickerButtonBorder",
    "lightRangePickerInputBorder",
    "lightFiltersClearAllButtonBorder",
    "lightThreeDotsMenuIconBackgroundBorder",
    "lightCardBorder",
  ],
  "#44525F": [
    "lightListTableText",
    "lightShowTableBodyText",
    "lightLoginViewSubTextColor",
    "lightDropdownButtonsPlaceholderText",
    "lightInputPlaceholderText",
    "lightDatePickerPlaceHolder",
    "lightDatePickerCalendarDaysOfWeekText",
    "lightVerticalTabsText",
    "lightVerticalTabsSlotText",
    "lightDropzoneText",
    "lightTableText",
    "lightTablePaginationText",
    "lightUnactivePaginationButtonText",
    "lightProgressBarText",
    "lightAcceptModalText",
    "lightBreadcrumbsText",
    "lightRangePickerInputPlaceholder",
    "lightFiltersHeaderText",
    "lightToastText",
    "lightCardDescription",
  ],
  "#C6CFD9": [
    "lightFormBorder",
    "lightListSkeletLoader",
    "lightListBorder",
    "lightDatePickerCalendarArrowButtonFocusRing",
    "lightDialogCloseButtonHoverBackground",
    "lightProgressBarUnfilledColor",
    "lightSkeletonBackgroundColor",
    "lightAcceptModalCloseIconHoverBackground",
    "lightFiltersCloseIconHoverBackground",
  ],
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
};

const LIGHT_DECISIONS: Record<string, string> = {
  lightPrimary: CANVAS_LIGHT.interactive,
  lightSidebar: "#F4F7FA",
  lightSidebarText: CANVAS_LIGHT.secondaryText,
  lightSidebarTextHover: CANVAS_LIGHT.primaryText,
  lightSidebarTextActive: CANVAS_LIGHT.primaryText,
  lightSidebarHeading: CANVAS_LIGHT.tertiaryText,
  lightSidebarIcons: CANVAS_LIGHT.tertiaryText,
  lightSidebarIconsHover: CANVAS_LIGHT.interactive,
  lightSidebarBorder: CANVAS_LIGHT.border,
  lightSidebarDevider: CANVAS_LIGHT.border,
  lightSidebarItemHover: CANVAS_LIGHT.raised,
  // Opaque, for the same MenuLink reason as darkSidebarItemActive.
  lightSidebarItemActive: CANVAS_LIGHT.selected,
  lightNavbarBorder: CANVAS_LIGHT.border,
  lightListTableRowHover: "#EDF1F6",
  lightListTablePaginationCurrentPageText: CANVAS_LIGHT.primaryText,
  lightInputBorder: CANVAS_LIGHT.fieldEdge,
  // There is no lightDropdownButtonsBorder token; setting one is silently ignored.
  lightRangePickerInputBorder: CANVAS_LIGHT.fieldEdge,
  lightDatePickerButtonBorder: CANVAS_LIGHT.fieldEdge,
  lightInputFocusBorder: CANVAS_LIGHT.interactive,
  lightFocusRing: CANVAS_LIGHT.interactive,
  lightInputErrorColor: CANVAS_LIGHT.failureLoud,
  lightRequiredIconColor: CANVAS_LIGHT.failureLoud,
  lightDropdownPicked: CANVAS_LIGHT.selected,
  // The vendor paints a closed select's value in the primary colour, making data read as a link.
  lightDropdownButtonsText: CANVAS_LIGHT.primaryText,
  lightDatePickerCalendarDateActiveButtonBackground: CANVAS_LIGHT.interactive,
  lightDropzoneBackgroundDragging: CANVAS_LIGHT.selected,
  lightDropzoneBorderDragging: CANVAS_LIGHT.interactive,
  lightAcceptModalConfirmButtonBackground: CANVAS_LIGHT.failureLoud,
  // The light destructive fill is dark, so its label is white; the derived near-black would fail contrast.
  lightAcceptModalConfirmButtonText: "#FFFFFF",
  lightAcceptModalWarningIcon: CANVAS_LIGHT.failureLoud,
  lightAcceptModalConfirmButtonBackgroundHover: "#8C231E",
  lightAcceptModalConfirmButtonFocus: "#8C231E",
  lightCreateViewSaveButtonText: "alias:lightButtonsText",
  lightCreateViewSaveButtonTextHover: "alias:lightButtonsText",
  lightEditViewSaveButtonText: "alias:lightButtonsText",
  lightEditViewSaveButtonTextHover: "alias:lightButtonsText",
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
  lightFormHeading: "alias:lightListTableHeading",
  lightFormFieldTextColor: "alias:lightListTableText",
  lightListTablePaginationTextHover: "alias:lightPrimary",
  lightShowTableHeadingBackground: "alias:lightFormHeading",
  lightShowTableUnderHeadingBackground: "alias:lightFormHeading",
  lightButtonsBackground: "alias:lightPrimary",
  lightButtonsBorder: "alias:lightPrimary",
  lightButtonsText: "alias:lightPrimaryContrast",
  lightButtonsHover: "alias:lightPrimary lighten",
  lightButtonsBorderHover: "alias:lightPrimary",
  lightButtonFocusRing: "alias:lightPrimary opacity:0.6",
  lightButtonGroupTextHover: "alias:lightPrimary",
  lightButtonGroupActiveBackground: "alias:lightPrimary",
  lightButtonGroupActiveText: "alias:lightPrimaryContrast",
  lightButtonGroupActiveFocusRing: "alias:lightPrimary opacity:0.6",
  lightDropdownMultipleSelectBackground: "alias:lightPrimaryOpacity",
  lightDropdownMultipleSelectText: "alias:lightPrimary",
  lightCheckboxBgUnchecked: "alias:lightPrimaryContrast opacity:0.2",
  lightCheckboxIconColor: "alias:lightPrimaryContrast lighten",
  lightCheckboxBorderColor: "alias:lightListTableText",
  lightToggleBgUnactive: "alias:lightPrimaryContrast",
  lightToggleBgActive: "alias:lightPrimary darken",
  lightToggleCircleUnactive: "alias:lightPrimary",
  lightToggleCircleActive: "alias:lightToggleBgUnactive",
  lightToggleRing: "alias:lightPrimary lighten",
  lightToggleBorderUnactive: "alias:lightPrimary lighten",
  lightToggleBorderActive: "alias:lightPrimary darken",
  lightInputTextHover: "alias:lightPrimary",
  lightInputBorderHover: "alias:lightInputBorder darken",
  lightVerticalTabsTextActive: "alias:lightPrimaryContrast",
  lightVerticalTabsBackgroundActive: "alias:lightPrimary",
  lightActivePaginationButtonBackground: "alias:lightPrimary",
  lightActivePaginationButtonText: "alias:lightPrimaryContrast",
  lightBreadcrumbsHomepageTextHover: "alias:lightPrimary",
  lightRangePickerButtonTextHover: "alias:lightPrimary",
  lightFiltersClearAllButtonTextHover: "alias:lightPrimary",
  lightThreeDotsMenuIconDotsHover: "alias:lightPrimary",
  lightUserMenuBorder: "#f3f4f6",
  lightUserMenuItemBackgroundHover: "alias:lightUserMenuBackground darken",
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
  // Iterate, never spread: both maps are keyed by colour, so a shared value would drop one appearance's group.
  for (const group of [DARK_TOKENS, LIGHT_TOKENS]) {
    for (const [value, names] of Object.entries(group)) {
      for (const name of names) flat[name] = value;
    }
  }
  const all = {
    ...flat,
    ...PINNED_FROM_3_29,
    ...STATUS_DECISIONS,
    ...DARK_DECISIONS,
    ...LIGHT_DECISIONS,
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

export type ContrastPair = {
  /** A token name, or a literal `#rrggbb` when the value is hardcoded in a vendor component. */
  fg: string;
  bg: string;
  /** The opaque surface under a translucent `bg`: required then, rejected otherwise. */
  over?: string;
  /** 4.5 for text up to 17px, 3 for large or bold text and for non-text boundaries. */
  floor: number;
  why: string;
};

export const CONTRAST_PAIRS: ContrastPair[] = [
  { fg: "darkSidebarText", bg: "darkSidebar", floor: 4.5, why: "every sidebar entry, 13px" },
  {
    fg: "darkSidebarText",
    bg: "darkSidebarItemActive",
    floor: 4.5,
    why:
      "MenuLink.vue line 14 adds only a background to the active entry, so the " +
      "one sidebar text colour must clear the floor on the pill as well as off it",
  },
  { fg: "darkSidebarText", bg: "darkSidebarItemHover", floor: 4.5, why: "the same colour under the pointer" },
  { fg: "darkSidebarTextActive", bg: "darkSidebarItemActive", floor: 4.5, why: "the current entry, 14px 600" },
  { fg: "darkSidebarTextHover", bg: "darkSidebarItemHover", floor: 4.5, why: "the entry under the pointer" },
  {
    fg: "darkSidebarHeading",
    bg: "darkSidebar",
    floor: 4.5,
    why: "the three section headings, 14px; at the vendor's 30% alpha they were 1.73:1",
  },
  { fg: "darkSidebarIcons", bg: "darkSidebar", floor: 3, why: "the entry icons, non-text" },
  { fg: "darkSidebarIconsHover", bg: "darkSidebarItemActive", floor: 3, why: "the current entry's icon" },
  { fg: "darkAnnouncementText", bg: "darkAnnouncementBG", floor: 4.5, why: "a menu badge's count, 11px" },
  { fg: "consoleTodoRing", bg: "consoleSurface", floor: 3, why: "the ring of a step to do, non-text, on a card" },
  { fg: "darkNavbarText", bg: "darkNavbar", floor: 4.5, why: "the breadcrumb bar" },
  { fg: "darkBreadcrumbsText", bg: "darkHtml", floor: 4.5, why: "the breadcrumb trail" },
  { fg: "lightSidebarText", bg: "lightSidebar", floor: 4.5, why: "every sidebar entry, 13px" },
  { fg: "lightSidebarText", bg: "lightSidebarItemActive", floor: 4.5, why: "the same shared-colour constraint" },
  { fg: "lightSidebarText", bg: "lightSidebarItemHover", floor: 4.5, why: "the same colour under the pointer" },
  {
    fg: "lightSidebarHeading",
    bg: "lightSidebar",
    floor: 4.5,
    why: "the four section headings; at 30% alpha they were 1.80:1",
  },

  {
    fg: "darkListTableHeadingText",
    bg: "darkListTableHeading",
    floor: 4.5,
    why: "the column names, 12px; the vendor pairing measured 4.06:1 on every list",
  },
  { fg: "darkListTableText", bg: "darkListTable", floor: 4.5, why: "every cell of every list" },
  { fg: "darkListTableText", bg: "darkListTableRowHover", floor: 4.5, why: "the same cell under the pointer" },
  { fg: "darkListTablePaginationText", bg: "darkListTablePaginationBackgoround", floor: 4.5, why: "the pager" },
  { fg: "lightListTableHeadingText", bg: "lightListTableHeading", floor: 4.5, why: "the column names, 12px" },
  { fg: "lightListTableText", bg: "lightListTable", floor: 4.5, why: "every cell of every list" },
  { fg: "lightListTableText", bg: "lightListTableRowHover", floor: 4.5, why: "the same cell under the pointer" },

  { fg: "darkShowTableHeadingText", bg: "darkShowTableHeadingBackground", floor: 4.5, why: "the field-name column" },
  { fg: "darkShowTableBodyText", bg: "darkShowTablesBodyBackground", floor: 4.5, why: "every value on a record page" },
  {
    fg: "lightShowTableBodyText",
    bg: "lightShowTablesBodyBackground",
    floor: 4.5,
    why: "every value on a record page",
  },

  { fg: "darkInputText", bg: "darkInputBackground", floor: 4.5, why: "everything anyone types" },
  {
    fg: "darkInputPlaceholderText",
    bg: "darkInputBackground",
    floor: 4.5,
    why:
      "a hint, but still read; raising it FURTHER is refused deliberately — a " +
      "placeholder as bright as a typed value makes an empty field look filled, " +
      "which on a withdrawal form is the more expensive mistake",
  },
  { fg: "darkInputBorder", bg: "darkForm", floor: 3, why: "the edge of an empty field has to be findable" },
  { fg: "darkTextLabel", bg: "darkForm", floor: 4.5, why: "every field label" },
  { fg: "lightInputText", bg: "lightInputBackground", floor: 4.5, why: "everything anyone types" },
  { fg: "lightInputBorder", bg: "lightForm", floor: 3, why: "the edge of an empty field has to be findable" },

  { fg: "darkButtonsText", bg: "darkPrimary", floor: 4.5, why: "the one primary button" },
  { fg: "lightButtonsText", bg: "lightPrimary", floor: 4.5, why: "the one primary button" },
  { fg: "darkCreateViewSaveButtonText", bg: "darkButtonsBackground", floor: 4.5, why: "Save is the primary button" },
  { fg: "darkEditViewSaveButtonText", bg: "darkButtonsBackground", floor: 4.5, why: "the same button on an edit" },
  { fg: "lightCreateViewSaveButtonText", bg: "lightButtonsBackground", floor: 4.5, why: "the same button in light" },
  { fg: "darkListViewButtonText", bg: "darkListViewButtonBackground", floor: 4.5, why: "the list toolbar" },
  {
    fg: "darkListViewButtonTextHover",
    bg: "darkListViewButtonBackgroundHover",
    floor: 4.5,
    why: "the same button under the pointer",
  },

  {
    fg: "darkAcceptModalConfirmButtonText",
    bg: "darkAcceptModalConfirmButtonBackground",
    floor: 4.5,
    why: "the word on the button that deletes; white on this red is 2.4:1",
  },
  {
    fg: "darkAcceptModalText",
    bg: "darkAcceptModalBackground",
    floor: 4.5,
    why: "the copy saying what will be destroyed",
  },
  {
    fg: "darkAcceptModalCancelButtonText",
    bg: "darkAcceptModalCancelButtonBackground",
    floor: 4.5,
    why: "the way out",
  },
  {
    fg: "lightAcceptModalConfirmButtonText",
    bg: "lightAcceptModalConfirmButtonBackground",
    floor: 4.5,
    why: "the same button in light",
  },

  {
    fg: "darkDropdownOptionsText",
    bg: "darkDropdownOptionsBackground",
    floor: 4.5,
    why: "every option in every select",
  },
  {
    fg: "darkDropdownButtonsText",
    bg: "darkDropdownButtonsBackground",
    floor: 4.5,
    why: "the closed select's own value",
  },
  {
    fg: "darkTooltipText",
    bg: "darkTooltipBackground",
    floor: 4.5,
    why: "tooltips carry the long form of truncated figures",
  },
  { fg: "darkToastText", bg: "darkToastBackground", floor: 4.5, why: "the only report a write ever gets" },
  { fg: "darkDialogBodyText", bg: "darkDialogBackgorund", floor: 4.5, why: "dialog copy" },
  { fg: "darkThreeDotsMenuBodyText", bg: "darkThreeDotsMenuBodyBackground", floor: 4.5, why: "the row actions menu" },
  { fg: "darkFiltersHeaderText", bg: "darkFiltersBackgroung", floor: 4.5, why: "the filter panel" },
  {
    fg: "lightDropdownOptionsText",
    bg: "lightDropdownOptionsBackground",
    floor: 4.5,
    why: "every option in every select",
  },
  { fg: "lightToastText", bg: "lightToastBackground", floor: 4.5, why: "the only report a write ever gets" },

  {
    fg: "darkProgressBarText",
    bg: "darkHtml",
    floor: 4.5,
    why: "the confirmation count; the vendor's #6B7280 here is 3.04:1",
  },
  { fg: "darkLoginViewTextColor", bg: "darkLoginViewPromptBackground", floor: 4.5, why: "the sign-in form" },
  {
    fg: "darkLoginViewSubTextColor",
    bg: "darkLoginViewPromptBackground",
    floor: 4.5,
    why: "the sign-in form's secondary copy",
  },
  { fg: "lightLoginViewTextColor", bg: "lightLoginViewPromptBackground", floor: 4.5, why: "the sign-in form" },

  { fg: "darkCardTitle", bg: "darkCardBackground", floor: 4.5, why: "card headings" },
  { fg: "darkCardDescription", bg: "darkCardBackground", floor: 4.5, why: "card copy" },
];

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
    // Whole decimal on purpose: AdminForth's darkenRGBA splits "0.05" into 0 and 05, and the test must not share that bug.
    a: parts.length > 3 ? Number(parts[3]) : 1,
  };
}

export function resolveColor(side: string, resolved: Record<string, string>): string {
  if (side.startsWith("#") || side.startsWith("rgb")) {
    return side;
  }
  const value = resolved[side];
  if (value === undefined) {
    throw new Error(`${side} is not an AdminForth style token`);
  }
  return value;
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
