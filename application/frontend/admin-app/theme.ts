/**
 * The console's colour, in one place, with its claims executable.
 *
 * Every name here is a token AdminForth already understands; the authoritative
 * list is node_modules/adminforth/dist/modules/styles.js and each key below is
 * spelled exactly as that file spells it, vendor typos included
 * (`darkFiltersBackgroung`, `darkDialogBackgorund`), so the two can be diffed
 * on a version bump. AdminForth types the config's `styles?: Object`
 * (Back.d.ts:1407), so NOTHING here is checked by the compiler —
 * theme.test.ts is the only check there is.
 *
 * Two things about AdminForth's resolver are worth knowing before adding to
 * this file (modules/styleGenerator.js):
 *
 *   - An `opacity:` alias is NOT a blend. It emits rgba() and the browser
 *     composites it over whatever is behind, so a token derived from a text
 *     colour drags the background towards the text.
 *   - mergeStyles resolves in key order against the PARTIALLY resolved map, so
 *     an alias naming a token styles.js defines later is handed the
 *     unresolved string, and "alias:darkPrimary opacity:0.28" reaches the CSS
 *     verbatim. Nothing errors; the element simply has no colour.
 *
 * The values themselves come from the console's design canvas. The canvas
 * fixes a dark console, and DARK_TOKENS below is that console. The light
 * appearance is derived from the same ROLES rather than invented: the
 * luminance ladder inverts, every role keeps its hue family, and the hues are
 * darkened until they clear the floor on a light surface — the canvas's own
 * #5DD6A0 measures 1.87:1 on white and would read as decoration rather than
 * state.
 */

/**
 * The palette the canvas fixes, named by the role it plays rather than by hue.
 * These are the names its Foundations artboard uses.
 */
export const CANVAS = {
  /* Surfaces. Elevation is a step in luminance, never a shadow. */
  sunken: "#090D11",
  shell: "#0B1015",
  base: "#0E1318",
  raised: "#151C23",
  overlay: "#1C242D",

  /* Lines. */
  border: "#212B35",
  borderStrong: "#2C3742",
  borderLoud: "#3E4B58",
  /* Loud enough to find the edge of an empty field. Never used as text. */
  fieldEdge: "#66737F",

  /* Content. */
  primaryText: "#E9EEF4",
  secondaryText: "#9AA7B4",
  tertiaryText: "#85909C",

  /* Role 1 — interactive. Links, focus, the one primary button. Never data. */
  interactive: "#6BA6FF",
  interactiveLoud: "#7FB3FF",
  /* The one opaque tint that says "you are here" / "this row is selected". */
  selected: "#172230",

  /* Role 2 — state. Always inside a labelled pill, never hue alone. */
  settled: "#5DD6A0",
  attention: "#F2B45C",
  failure: "#FF8A80",
} as const;

/**
 * Role 4 — chain identity. Wayfinding only, never a status.
 *
 * Kept in its own map, and deliberately NOT merged with the state hues above,
 * because two pairs nearly collide: Solana's #19E3A0 sits beside "settled"
 * #5DD6A0 and Tron's #FF5C5C beside "failure" #FF8A80. Spending one value on
 * both jobs is what makes a Tron chip read as an error — the exact case the
 * canvas's own Rule callout exists to prevent. The separation is asserted in
 * theme.test.ts rather than left to whoever edits this next.
 *
 * A hue here never appears without its mark AND its word, which is why these
 * are allowed to fail 3:1: they carry nothing on their own.
 */
export const CHAIN_HUES = {
  bitcoin: "#F7931A",
  ethereum: "#8FA2F5",
  solana: "#19E3A0",
  tron: "#FF5C5C",
  xrpl: "#3BC2F0",
  bsc: "#F0B90B",
} as const;

/**
 * Pill triples: fill, edge, and the word's colour. Every state on every board
 * is one of these four, at 20px inline or 22px standalone.
 *
 * A mode pill (testnet / mainnet) carries no dot — that is how a deployment
 * mode is told from a transaction state at a glance.
 */
export const PILLS = {
  positive: { fill: "#16302A", edge: "#27543F", text: "#5DD6A0" },
  warning: { fill: "#3A2E17", edge: "#5C4620", text: "#F2B45C" },
  negative: { fill: "#3A1C1A", edge: "#6B3330", text: "#FF8A80" },
  neutral: { fill: "#1C242D", edge: "#3E4B58", text: "#9AA7B4" },
} as const;

/** The same roles, inverted, for the light appearance. */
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

/**
 * The bulk of the theme: a canvas value, and every AdminForth token that takes
 * it.
 *
 * These two maps are derived, not authored one line at a time. Each token's
 * NAME picks the family (a `...Border` is a line, a `...TextHover` is text
 * however it ends) and the vendor's own value picks the step on the luminance
 * ladder, so AdminForth's internal hierarchy — page under surface under raised
 * under border — survives the re-colour instead of being re-invented. Reading
 * the family off the value instead put every border on a surface colour and
 * painted twelve hover-text tokens with a background; both are invisible, and
 * both were caught here rather than on screen.
 *
 * Anything the derivation cannot decide is in DARK_DECISIONS below, and
 * theme.test.ts fails if a vendor token is left with a vendor grey.
 */
const DARK_TOKENS: Record<string, string[]> = {
  "#1C242D": [
     "darkSecondaryLighten", "darkListSkeletLoader", "darkListTableHeading",
     "darkListTablePaginationBackgoroundHover", "darkListTablePaginationFocusRing",
     "darkListViewButtonBackgroundHover", "darkListViewButtonFocusRing",
     "darkShowViewButtonBackgroundHover", "darkShowViewButtonFocusRing",
     "darkCreateViewButtonBackgroundHover", "darkCreateViewButtonFocusRing",
     "darkEditViewButtonBackgroundHover", "darkEditViewButtonFocusRing",
     "darkLoginViewBackground", "darkButtonGroupFocusRing", "darkButtonGroupBackgroundHover",
     "darkDropdownButtonsBackground", "darkDropdownOptionsBackground",
     "darkDropdownMultipleSelectIconFocusBackground", "darkCheckboxBgUnchecked",
     "darkInputBackground", "darkInputHover", "darkInputFocusRing",
     "darkDatePickerButtonBackground", "darkDatePickerCalendarBackground",
     "darkDatePickerCalendarArrowButtonBackground", "darkTooltipBackground",
     "darkVerticalTabsBackgroundHover", "darkDialogBackgorund", "darkTableHeadingBackground",
     "darkUnactivePaginationButtonHoverBackground", "darkProgressBarUnfilledColor",
     "darkSkeletonBackgroundColor", "darkAcceptModalBackground",
     "darkAcceptModalCancelButtonBackgroundHover", "darkRangePickerButtonBackgroundHover",
     "darkRangePickerFocusRing", "darkRangePickerInputBackground",
     "darkFiltersClearAllButtonBackgroundHover", "darkFiltersClearAllButtonFocus",
     "darkThreeDotsMenuIconBackgroundHover", "darkThreeDotsMenuBodyBackground",
     "darkToastCloseIconBackgroundHover", "darkCardBackgroundHover",
  ],
  "#E9EEF4": [
     "darkListTablePaginationTextHover", "darkListViewButtonTextHover",
     "darkShowViewButtonTextHover", "darkCreateViewButtonTextHover",
     "darkCreateViewSaveButtonTextHover", "darkEditViewButtonTextHover",
     "darkEditViewSaveButtonTextHover", "darkLoginViewTextColor", "darkLoginViewSubTextColor",
     "darkDropdownButtonsText", "darkTextLabel", "darkToggleCircleActive", "darkInputText",
     "darkInputTextHover", "darkDatePickerButtonText", "darkDatePickerCalendarMainText",
     "darkDatePickerCalendarDateButtonText", "darkDatePickerCalendarDateActiveButtonText",
     "darkTooltipText", "darkVerticalTabsTextHover", "darkDialogHeaderText",
     "darkDialogCloseButtonHover", "darkTablePaginationNumeration",
     "darkTablePaginationInputText", "darkUnactivePaginationButtonHoverText",
     "darkAcceptModalCloseIconHover", "darkAcceptModalWarningIcon",
     "darkAcceptModalConfirmButtonText", "darkAcceptModalCancelButtonTextHover",
     "darkBreadcrumbsHomepageTextHover", "darkRangePickerButtonTextHover",
     "darkRangePickerInputText", "darkFiltersCloseIconHover",
     "darkFiltersClearAllButtonTextHover", "darkThreeDotsMenuIconDotsHover",
     "darkThreeDotsMenuBodyTextHover", "darkToastCloseIconHover", "darkCardTitle",
     "darkUserMenuText", "darkUserMenuItemText", "darkUserMenuItemTextHover",
  ],
  "#9AA7B4": [
     "darkNavbarText", "darkSidebarText", "darkListTableHeadingText", "darkListTableText",
     "darkListTablePaginationText", "darkListTablePaginationCurrentPageText",
     "darkListTablePaginationHelpText", "darkListViewButtonText", "darkShowTableHeadingText",
     "darkShowTableUnderHeadingText", "darkShowTableBodyText", "darkShowViewButtonText",
     "darkCreateViewButtonText", "darkEditViewButtonText", "darkLoginViewPromptText",
     "darkButtonGroupText", "darkDropdownButtonsPlaceholderText", "darkInputPlaceholderText",
     "darkDatePickerPlaceHolder", "darkDatePickerCalendarDaysOfWeekText", "darkVerticalTabsText",
     "darkVerticalTabsSlotText", "darkDialogBodyText", "darkDropzoneText", "darkTableHeadingText",
     "darkTableText", "darkTablePaginationText", "darkUnactivePaginationButtonText",
     "darkAcceptModalText", "darkAcceptModalCancelButtonText", "darkBreadcrumbsHomepageText",
     "darkBreadcrumbsText", "darkRangePickerButtonText", "darkRangePickerInputPlaceholder",
     "darkFiltersHeaderText", "darkFiltersClearAllButtonText", "darkThreeDotsMenuBodyText",
     "darkToastText", "darkCardDescription",
  ],
  "#151C23": [
     "darkSecondary", "darkSidebar", "darkForm", "darkListTable", "darkListTableRowHover",
     "darkListTablePaginationBackgoround", "darkListViewButtonBackground",
     "darkShowViewButtonBackground", "darkCreateViewButtonBackground",
     "darkEditViewButtonBackground", "darkLoginViewPromptBackground", "darkButtonGroupBackground",
     "darkToggleBgUnactive", "darkVerticalTabsBackground", "darkDropzoneBackground",
     "darkTableEvenBackground", "darkTablePaginationInputBackground",
     "darkUnactivePaginationButtonBackground", "darkAcceptModalCancelButtonBackground",
     "darkAcceptModalCancelButtonFocus", "darkRangePickerButtonBackground",
     "darkFiltersBackgroung", "darkFiltersClearAllButtonBackground",
     "darkThreeDotsMenuIconBackground", "darkToastBackground", "darkToastCloseIconBackground",
     "darkCardBackground",
  ],
  "#2C3742": [
     "darkListBorder", "darkListTablePaginationBorder", "darkListViewButtonBorder",
     "darkShowViewButtonBorder", "darkCreateViewButtonBorder", "darkEditViewButtonBorder",
     "darkButtonGroupBorder", "darkDropdownButtonsBorder", "darkInputBorder",
     "darkDatePickerButtonBorder", "darkDialogBreakLine", "darkDropzoneBorder",
     "darkAcceptModalCancelButtonBorder", "darkRangePickerButtonBorder",
     "darkRangePickerInputBorder", "darkFiltersClearAllButtonBorder",
     "darkThreeDotsMenuIconBackgroundBorder", "darkCardBorder",
  ],
  "#85909C": [
     "darkDropdownMultipleSelectIcon", "darkDropdownMultipleSelectIconHover",
     "darkDropdownMultipleSelectIconFocus", "darkInputIconColor", "darkRequiredIconColor",
     "darkDatePickerIcon", "darkDialogCloseButton", "darkDropzoneIcon", "darkProgressBarText",
     "darkSkeletonIconColor", "darkAcceptModalCloseIcon", "darkBreadcrumbsArrowIcon",
     "darkFiltersCloseIcon", "darkThreeDotsMenuIconDots", "darkThreeDotsMenuIconFocus",
     "darkToastCloseIcon", "darkToastCloseIconFocusRing",
  ],
  "#222C36": [
     "darkDropdownOptionsHoverBackground", "darkDatePickerCalendarArrowButtonBackgroundHover",
     "darkDatePickerCalendarDateButtonBackgroundHover", "darkDialogCloseButtonHoverBackground",
     "darkDropzoneBackgroundHover", "darkAcceptModalCloseIconHoverBackground",
     "darkFiltersCloseIconHoverBackground", "darkThreeDotsMenuBodyBackgroundHover",
  ],
  "#0E1318": [
     "darkHtml", "darkNavbar", "darkList", "darkTableBackground", "darkTableOddBackground",
  ],
  "#212B35": [
     "darkFormBorder", "darkShowTableBodyBorder", "darkTableBorder",
     "darkTablePaginationInputBorder", "darkUnactivePaginationButtonBorder",
  ],
  "#3E4B58": [
     "darkDatePickerCalendarArrowButtonFocusRing", "darkDropzoneBorderHover",
  ],
  "#66737F": [
     "darkNavbarBorder",
  ],

};

const LIGHT_TOKENS: Record<string, string[]> = {
  "#FFFFFF": [
     "lightHtml", "lightSecondary", "lightNavbar", "lightSidebar", "lightForm", "lightList",
     "lightListTable", "lightListTableRowHover", "lightListTablePaginationBackgoround",
     "lightListViewButtonBackground", "lightShowViewButtonBackground",
     "lightCreateViewButtonBackground", "lightEditViewButtonBackground",
     "lightLoginViewBackground", "lightLoginViewPromptBackground", "lightButtonGroupBackground",
     "lightDropdownButtonsBackground", "lightDropdownOptionsBackground", "lightInputBackground",
     "lightDatePickerButtonBackground", "lightDatePickerCalendarBackground",
     "lightDatePickerCalendarArrowButtonBackground", "lightTooltipBackground",
     "lightVerticalTabsBackground", "lightDialogBackgorund", "lightDropzoneBackground",
     "lightTableBackground", "lightTableHeadingBackground", "lightTableEvenBackground",
     "lightTableOddBackground", "lightTablePaginationInputBackground",
     "lightUnactivePaginationButtonBackground", "lightAcceptModalBackground",
     "lightAcceptModalCancelButtonBackground", "lightRangePickerButtonBackground",
     "lightRangePickerInputBackground", "lightFiltersBackgroung",
     "lightFiltersClearAllButtonBackground", "lightThreeDotsMenuIconBackground",
     "lightThreeDotsMenuBodyBackground", "lightToastBackground", "lightToastCloseIconBackground",
     "lightCardBackground", "lightUserMenuBackground",
  ],
  "#111A22": [
     "lightNavbarText", "lightListTablePaginationText", "lightListViewButtonText",
     "lightShowViewButtonText", "lightCreateViewButtonText", "lightEditViewButtonText",
     "lightLoginViewTextColor", "lightButtonGroupText", "lightDropdownOptionsText",
     "lightTextLabel", "lightToggleText", "lightInputText", "lightDatePickerButtonText",
     "lightDatePickerCalendarText", "lightDatePickerCalendarDateButtonText",
     "lightDatePickerCalendarDateActiveButtonText", "lightTooltipText", "lightDialogHeaderText",
     "lightDialogCloseButtonHover", "lightTablePaginationNumeration",
     "lightTablePaginationInputText", "lightSkeletonIconColor", "lightAcceptModalCloseIconHover",
     "lightAcceptModalConfirmButtonText", "lightAcceptModalCancelButtonText",
     "lightRangePickerButtonText", "lightRangePickerInputText", "lightFiltersCloseIconHover",
     "lightFiltersClearAllButtonText", "lightThreeDotsMenuIconDots", "lightThreeDotsMenuBodyText",
     "lightThreeDotsMenuBodyTextHover", "lightToastCloseIconHover",
     "lightToastCloseIconFocusRing", "lightUserMenuText", "lightUserMenuItemText",
     "lightUserMenuItemTextHover",
  ],
  "#F2F5F8": [
     "lightSecondaryDarken", "lightListTableHeading", "lightListTablePaginationBackgoroundHover",
     "lightListTablePaginationFocusRing", "lightListViewButtonBackgroundHover",
     "lightListViewButtonFocusRing", "lightShowViewButtonBackgroundHover",
     "lightShowViewButtonFocusRing", "lightCreateViewButtonBackgroundHover",
     "lightCreateViewButtonFocusRing", "lightEditViewButtonBackgroundHover",
     "lightEditViewButtonFocusRing", "lightButtonGroupFocusRing",
     "lightButtonGroupBackgroundHover", "lightDropdownOptionsHoverBackground",
     "lightDropdownPicked", "lightDropdownMultipleSelectIconFocusBackground",
     "lightInputBackgroundHover", "lightInputFocusRing",
     "lightDatePickerCalendarArrowButtonBackgroundHover",
     "lightDatePickerCalendarDateButtonBackgroundHover", "lightVerticalTabsBackgroundHover",
     "lightDropzoneBackgroundHover", "lightUnactivePaginationButtonHoverBackground",
     "lightAcceptModalCancelButtonBackgroundHover", "lightAcceptModalCancelButtonFocus",
     "lightRangePickerButtonBackgroundHover", "lightRangePickerFocusRing",
     "lightFiltersClearAllButtonBackgroundHover", "lightFiltersClearAllButtonFocus",
     "lightThreeDotsMenuIconBackgroundHover", "lightThreeDotsMenuBodyBackgroundHover",
     "lightToastCloseIconBackgroundHover", "lightCardBackgroundHover",
  ],
  "#5A6773": [
     "lightSidebarText", "lightListTableHeadingText", "lightListTablePaginationCurrentPageText",
     "lightListTablePaginationHelpText", "lightShowTableHeadingText",
     "lightShowTableUnderHeadingText", "lightLoginViewPromptText",
     "lightDropdownMultipleSelectIcon", "lightDropdownMultipleSelectIconHover",
     "lightDropdownMultipleSelectIconFocus", "lightInputIconColor", "lightRequiredIconColor",
     "lightDatePickerIcon", "lightVerticalTabsTextHover", "lightDialogCloseButton",
     "lightDialogBodyText", "lightDropzoneIcon", "lightTableHeadingText",
     "lightUnactivePaginationButtonHoverText", "lightAcceptModalCloseIcon",
     "lightAcceptModalWarningIcon", "lightBreadcrumbsHomepageText", "lightBreadcrumbsArrowIcon",
     "lightFiltersCloseIcon", "lightThreeDotsMenuIconFocus", "lightToastCloseIcon",
     "lightCardTitle",
  ],
  "#8C9AA8": [
     "lightNavbarBorder", "lightListTablePaginationBorder", "lightListViewButtonBorder",
     "lightShowTableBodyBorder", "lightShowViewButtonBorder", "lightCreateViewButtonBorder",
     "lightEditViewButtonBorder", "lightButtonGroupBorder", "lightDropownButtonsBorder",
     "lightInputBorder", "lightDatePickerButtonBorder", "lightDialogBreakLine",
     "lightDropzoneBorder", "lightDropzoneBorderHover", "lightTableBorder",
     "lightTablePaginationInputBorder", "lightUnactivePaginationButtonBorder",
     "lightAcceptModalCancelButtonBorder", "lightRangePickerButtonBorder",
     "lightRangePickerInputBorder", "lightFiltersClearAllButtonBorder",
     "lightThreeDotsMenuIconBackgroundBorder", "lightCardBorder",
  ],
  "#44525F": [
     "lightListTableText", "lightShowTableBodyText", "lightLoginViewSubTextColor",
     "lightDropdownButtonsPlaceholderText", "lightInputPlaceholderText",
     "lightDatePickerPlaceHolder", "lightDatePickerCalendarDaysOfWeekText",
     "lightVerticalTabsText", "lightVerticalTabsSlotText", "lightDropzoneText", "lightTableText",
     "lightTablePaginationText", "lightUnactivePaginationButtonText", "lightProgressBarText",
     "lightAcceptModalText", "lightBreadcrumbsText", "lightRangePickerInputPlaceholder",
     "lightFiltersHeaderText", "lightToastText", "lightCardDescription",
  ],
  "#C6CFD9": [
     "lightFormBorder", "lightListSkeletLoader", "lightListBorder",
     "lightDatePickerCalendarArrowButtonFocusRing", "lightDialogCloseButtonHoverBackground",
     "lightProgressBarUnfilledColor", "lightSkeletonBackgroundColor",
     "lightAcceptModalCloseIconHoverBackground", "lightFiltersCloseIconHoverBackground",
  ],

};

/**
 * What the derivation cannot decide: brand, state, and the four places the
 * canvas deliberately departs from AdminForth's own hierarchy.
 *
 * Every entry here is a judgement with a reason. A value that merely restates
 * what the derivation already produces does not belong in this map — it would
 * be a line to re-check on every version bump for no gain.
 */
const DARK_DECISIONS: Record<string, string> = {
  /* ---- Brand ------------------------------------------------------ */
  darkPrimary: CANVAS.interactive,
  // The canvas puts the shell colour on the primary button's label rather than
  // black: `alias:darkPrimary inverse` returns pure black, which is heavier
  // than anything else on the page.
  darkButtonsText: CANVAS.shell,
  darkAnnouncementText: CANVAS.shell,

  /* ---- The shell is DARKER than the content it frames -------------- */
  // AdminForth ships sidebar and content on the same #1f2937, so the console
  // reads as one undifferentiated slab. The canvas drops the sidebar a step
  // below the page instead, which is what makes the content look lit.
  darkSidebar: CANVAS.shell,
  darkNavbar: CANVAS.base,
  darkSidebarBorder: CANVAS.border,
  darkSidebarDevider: CANVAS.border,
  // The vendor's default here is #e5e7eb — a near-white rule down the side of
  // a dark console, plainly a light-mode value left in the dark map.
  darkNavbarBorder: CANVAS.border,
  darkSidebarText: CANVAS.secondaryText,
  darkSidebarTextHover: CANVAS.primaryText,
  darkSidebarTextActive: CANVAS.primaryText,
  darkSidebarHeading: CANVAS.tertiaryText,
  darkSidebarIcons: CANVAS.tertiaryText,
  darkSidebarIconsHover: CANVAS.interactive,
  darkSidebarItemHover: CANVAS.raised,
  // Opaque, not `alias:darkSidebarText opacity:0.4`. MenuLink.vue puts no text
  // class on the active entry — only `dark:bg-darkSidebarItemActive` (line 14)
  // — so the ONE sidebar text colour has to clear the floor on the pill as
  // well as off it. The vendor's 40% wash of the text colour left the entry
  // naming your location at 2.75:1, the hardest thing in the sidebar to read.
  darkSidebarItemActive: CANVAS.selected,

  /* ---- A hover that is actually visible ---------------------------- */
  // The derivation puts the row hover on the same step as the table surface,
  // because the vendor's own two values sit on the same rung. A hover you
  // cannot see is not a hover.
  darkListTableRowHover: "#1A222B",
  // The page you are on should be the brightest number in the pager.
  darkListTablePaginationCurrentPageText: CANVAS.primaryText,

  /* ---- Fields need a findable edge --------------------------------- */
  // An input on a dark console with a border one step off its own fill is a
  // rectangle you have to hunt for. The canvas gives the field edge its own
  // value, louder than any other line on the page, and uses it nowhere else.
  darkInputBorder: CANVAS.fieldEdge,
  darkDropdownButtonsBorder: CANVAS.fieldEdge,
  darkRangePickerInputBorder: CANVAS.fieldEdge,
  darkDatePickerButtonBorder: CANVAS.fieldEdge,
  darkInputBorderHover: CANVAS.tertiaryText,
  darkInputFocusBorder: CANVAS.interactiveLoud,
  darkFocusRing: CANVAS.interactiveLoud,
  darkInputErrorColor: CANVAS.failure,
  darkRequiredIconColor: CANVAS.failure,

  /* ---- Selection -------------------------------------------------- */
  darkDropdownPicked: CANVAS.selected,
  darkDatePickerCalendarDateActiveButtonBackground: CANVAS.interactive,
  darkDatePickerCalendarDateActiveButtonText: CANVAS.shell,
  darkDropzoneBackgroundDragging: CANVAS.selected,
  darkDropzoneBorderDragging: CANVAS.interactive,

  /* ---- Destroy is a tinted pill, not a slab of red ----------------- */
  // The canvas draws no solid red button anywhere: a destructive action wears
  // the negative PILL — tinted fill, its own edge, the word in #FF8A80. The
  // obvious alternative, a #FF5C5C fill, is refused twice over: white on it is
  // 2.4:1, and #FF5C5C is Tron's identity hue, so a red Delete button and a
  // Tron chip would be the same colour doing two jobs.
  darkAcceptModalConfirmButtonBackground: PILLS.negative.fill,
  darkAcceptModalConfirmButtonBackgroundHover: "#4A2320",
  darkAcceptModalConfirmButtonFocus: "#4A2320",
  darkAcceptModalConfirmButtonText: PILLS.negative.text,
  darkAcceptModalWarningIcon: PILLS.negative.text,

  /* ---- Save is a commit, not a destroy ----------------------------- */
  // AdminForth ships Save as #EF4444 — the same red ShowView.vue hardcodes on
  // Delete and AcceptModal uses for its confirm fill. Two ghost buttons in one
  // breadcrumb bar, same size, same weight, same colour, opposite consequence.
  // Save takes the primary; Delete keeps red, so the pair is distinguishable
  // again. Neither relies on colour alone: Save keeps its word and floppy
  // icon, Delete keeps its word and bin.
  darkCreateViewSaveButtonText: CANVAS.interactive,
  darkCreateViewSaveButtonTextHover: CANVAS.interactiveLoud,
  darkEditViewSaveButtonText: CANVAS.interactive,
  darkEditViewSaveButtonTextHover: CANVAS.interactiveLoud,
};

const LIGHT_DECISIONS: Record<string, string> = {
  lightPrimary: CANVAS_LIGHT.interactive,
  lightSidebar: "#F4F7FA",
  lightSidebarText: CANVAS_LIGHT.secondaryText,
  lightSidebarTextHover: CANVAS_LIGHT.primaryText,
  lightSidebarTextActive: CANVAS_LIGHT.primaryText,
  // Was `alias:lightSidebarText opacity:0.3` — the four section headings
  // composited to 1.80:1, making the navigation's own structure the least
  // legible text on the page.
  lightSidebarHeading: CANVAS_LIGHT.tertiaryText,
  lightSidebarIcons: CANVAS_LIGHT.tertiaryText,
  lightSidebarIconsHover: CANVAS_LIGHT.interactive,
  lightSidebarBorder: CANVAS_LIGHT.border,
  lightSidebarDevider: CANVAS_LIGHT.border,
  lightSidebarItemHover: CANVAS_LIGHT.raised,
  // Opaque, for the same MenuLink reason as the dark appearance: the active
  // and inactive entries share one text colour.
  lightSidebarItemActive: CANVAS_LIGHT.selected,
  lightNavbarBorder: CANVAS_LIGHT.border,
  lightListTableRowHover: "#EDF1F6",
  lightListTablePaginationCurrentPageText: CANVAS_LIGHT.primaryText,
  lightInputBorder: CANVAS_LIGHT.fieldEdge,
  // No lightDropdownButtonsBorder exists: the vendor gives the dark appearance
  // a dropdown border token and the light one none. Setting the name anyway is
  // silent — no Tailwind class is generated and the element keeps its default.
  lightRangePickerInputBorder: CANVAS_LIGHT.fieldEdge,
  lightDatePickerButtonBorder: CANVAS_LIGHT.fieldEdge,
  lightInputFocusBorder: CANVAS_LIGHT.interactive,
  lightFocusRing: CANVAS_LIGHT.interactive,
  lightInputErrorColor: CANVAS_LIGHT.failureLoud,
  lightRequiredIconColor: CANVAS_LIGHT.failureLoud,
  lightDropdownPicked: CANVAS_LIGHT.selected,
  // The vendor renders a closed select's own VALUE in the primary colour, so
  // every chosen network and asset reads as a link. Role 1 is interactive and
  // nothing else; a selected value is data.
  lightDropdownButtonsText: CANVAS_LIGHT.primaryText,
  lightDatePickerCalendarDateActiveButtonBackground: CANVAS_LIGHT.interactive,
  lightDropzoneBackgroundDragging: CANVAS_LIGHT.selected,
  lightDropzoneBorderDragging: CANVAS_LIGHT.interactive,
  lightAcceptModalConfirmButtonBackground: CANVAS_LIGHT.failureLoud,
  // The light appearance's destructive fill is DARK, so its label goes the
  // other way from the dark appearance's: white on #A32B25 is 7.6:1, while the
  // derivation's near-black would be 2.45:1. One rule — a filled semantic
  // button's label is whichever end of the ramp the fill is not.
  lightAcceptModalConfirmButtonText: "#FFFFFF",
  lightAcceptModalWarningIcon: CANVAS_LIGHT.failureLoud,
  lightAcceptModalConfirmButtonBackgroundHover: "#8C231E",
  lightAcceptModalConfirmButtonFocus: "#8C231E",
  lightCreateViewSaveButtonText: CANVAS_LIGHT.interactive,
  lightCreateViewSaveButtonTextHover: CANVAS_LIGHT.interactiveLoud,
  lightEditViewSaveButtonText: CANVAS_LIGHT.interactive,
  lightEditViewSaveButtonTextHover: CANVAS_LIGHT.interactiveLoud,
};

/**
 * The console's own namespace.
 *
 * `custom/*.vue` carries hundreds of raw Tailwind greys — `text-gray-400
 * dark:text-gray-300` — so the hand-written panels and the generated views
 * were being painted from two palettes kept in step by eye. These names give
 * the panels the SAME values the generated views get, spelled as classes they
 * can use: `text-consoleTextDim`, `bg-consoleSurface`, `border-consoleLine`.
 *
 * Deliberately outside the vendor's `dark*`/`light*` namespaces so an
 * AdminForth version bump cannot collide with them. `custom/` is copied into
 * the SPA's `src/custom/`, which is inside Tailwind's content glob, so the
 * classes compile.
 */
const CONSOLE_NAMESPACE: Record<string, string> = {
  consolePage: CANVAS.base,
  consoleShell: CANVAS.shell,
  consoleSurface: CANVAS.raised,
  consoleRaised: CANVAS.overlay,
  consoleSunken: CANVAS.sunken,

  consoleLine: CANVAS.border,
  consoleLineStrong: CANVAS.borderStrong,
  consoleLineLoud: CANVAS.borderLoud,
  consoleFieldEdge: CANVAS.fieldEdge,

  consoleText: CANVAS.primaryText,
  consoleTextDim: CANVAS.secondaryText,
  consoleTextFaint: CANVAS.tertiaryText,

  consoleLink: CANVAS.interactive,
  consoleLinkLoud: CANVAS.interactiveLoud,
  consoleSelected: CANVAS.selected,

  consolePositive: CANVAS.settled,
  consoleWarning: CANVAS.attention,
  consoleNegative: CANVAS.failure,

  /* The pill triples, as classes. */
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

  /* Role 4. Never a status. */
  chainBitcoin: CHAIN_HUES.bitcoin,
  chainEthereum: CHAIN_HUES.ethereum,
  chainSolana: CHAIN_HUES.solana,
  chainTron: CHAIN_HUES.tron,
  chainXrpl: CHAIN_HUES.xrpl,
  chainBsc: CHAIN_HUES.bsc,
};

/** The flat map AdminForth's `customization.styles.colors` takes. */
export const CONSOLE_COLORS: Record<string, string> = (() => {
  const flat: Record<string, string> = {};
  // Iterated, never spread together: both maps are keyed by COLOUR, so
  // `{...DARK_TOKENS, ...LIGHT_TOKENS}` would drop one appearance's whole
  // group the day the two palettes happen to share a value.
  for (const group of [DARK_TOKENS, LIGHT_TOKENS]) {
    for (const [value, names] of Object.entries(group)) {
      for (const name of names) flat[name] = value;
    }
  }
  // Two passes on purpose: the grouped maps above carry the mechanical
  // derivation, and a decision always wins over it.
  const all = { ...flat, ...DARK_DECISIONS, ...LIGHT_DECISIONS, ...CONSOLE_NAMESPACE };
  // `transformObject` (modules/utils.js:248-254) deletes the substring "Main"
  // from every key it is handed and re-files the value under the shortened
  // name. AdminForth has exactly one such token —
  // darkDatePickerCalendarMainText — so setting it produces a
  // `darkDatePickerCalendarText` no Tailwind class ever reads, and the day
  // numbers silently keep the vendor's value. Dropped here rather than left to
  // look set. Unreachable until the vendor renames it.
  for (const name of Object.keys(all)) {
    if (name.includes("Main")) delete all[name];
  }
  return all;
})();

/**
 * Everything in `customization.styles` is JSON-stringified into the SPA's own
 * `tailwind.config.js` under `theme.extend` (codeInjector.js:678-683), so the
 * object is not limited to colours: any Tailwind theme key works. That is how
 * the console gets its geometry without a stylesheet.
 *
 * Two hard limits, both silent:
 *   - STRINGS ONLY. `deepMerge` index-copies an array into {"0":…,"1":…}, so a
 *     font stack written as an array and Tailwind's own
 *     `fontSize: ['13px', { lineHeight }]` tuple both arrive as objects
 *     Tailwind cannot read. Separate keys instead.
 *   - No key may contain the substring `Main`: `transformObject` strips it and
 *     renames the key out from under you.
 */
export const CONSOLE_STYLES = {
  colors: CONSOLE_COLORS,

  /**
   * Flat, everywhere, permanently.
   *
   * The canvas states it as a rule — "elevation is a step in luminance, never
   * a shadow" — and the palette above is built to carry it: five surfaces one
   * luminance step apart. This is safe ONLY alongside that ramp; dropping
   * shadows on the vendor's #1f2937-on-#111827 would leave a raised panel with
   * nothing at all to tell it from its background.
   *
   * Every key the vendor's SPA actually uses is named, including the two it
   * defines itself, because an unnamed key keeps Tailwind's default.
   */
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
  },

  /**
   * System stacks only. The console loads no webfont today and the canvas
   * keeps it that way: money reads better in the platform's own mono, and a
   * font that arrives over the network is a figure that renders late.
   */
  fontFamily: {
    sans: "ui-sans-serif, system-ui, -apple-system, 'Segoe UI', Roboto, sans-serif",
    mono: "ui-monospace, SFMono-Regular, Menlo, Consolas, 'Liberation Mono', monospace",
  },

  /**
   * 4 control · 6 card · 10 modal · full pill. `rounded-default` is the
   * vendor's own token and is the one the generated views lean on, so it takes
   * the card value: cards outnumber controls in what it touches.
   */
  borderRadius: {
    DEFAULT: "4px",
    default: "6px",
    sm: "4px",
    md: "4px",
    lg: "6px",
    xl: "10px",
    "2xl": "10px",
  },

  /**
   * Sidebar.vue:35 renders the brand name with `text-lightNavbarText-size`, a
   * Tailwind class for a fontSize key that has never existed in styles.js — so
   * the console's own name has had no size rule at all. One line revives it.
   */
  fontSize: {
    "lightNavbarText-size": "14px",
  },
} as const;

/** One contrast claim: a foreground, what it sits on, and the floor it must clear. */
export type ContrastPair = {
  /** A token name, or a literal `#rrggbb` when the value is hardcoded in a vendor component. */
  fg: string;
  bg: string;
  /**
   * The opaque surface a TRANSLUCENT `bg` is painted on. Required in that
   * case and rejected otherwise.
   *
   * A pill declared `alias:darkPrimary opacity:0.28` is rgba() in the
   * stylesheet; what the reader sees is that colour composited over whatever
   * is behind it, which is 28% of the way from the sidebar to the primary,
   * not the primary. Reading it raw reports the ratio of a colour that never
   * appears — and reports it as FAILING, because the raw value is far lighter
   * than the composite. The first run of this file did exactly that and
   * accused two correct tokens.
   */
  over?: string;
  /** 4.5 for text up to 17px, 3 for large or bold text and for non-text boundaries. */
  floor: number;
  why: string;
};

/**
 * What the theme claims, as assertions rather than as end-of-line comments.
 *
 * A literal `#rrggbb` on either side means the value is hardcoded in one of
 * AdminForth's own components and cannot be themed; it is written here so the
 * pair still fails if OUR side drifts into it.
 */
export const CONTRAST_PAIRS: ContrastPair[] = [
  /* ---- The shell ------------------------------------------------- */
  { fg: "darkSidebarText", bg: "darkSidebar", floor: 4.5, why: "every sidebar entry, 13px" },
  {
    fg: "darkSidebarText",
    bg: "darkSidebarItemActive",
    floor: 4.5,
    why: "MenuLink.vue line 14 adds only a background to the active entry, so the "
      + "one sidebar text colour must clear the floor on the pill as well as off it",
  },
  { fg: "darkSidebarText", bg: "darkSidebarItemHover", floor: 4.5, why: "the same colour under the pointer" },
  {
    fg: "darkSidebarHeading",
    bg: "darkSidebar",
    floor: 4.5,
    why: "the four section headings; at the vendor's 30% alpha they were 1.73:1",
  },
  { fg: "darkSidebarIcons", bg: "darkSidebar", floor: 3, why: "the entry icons, non-text" },
  { fg: "darkNavbarText", bg: "darkNavbar", floor: 4.5, why: "the breadcrumb bar" },
  { fg: "darkBreadcrumbsText", bg: "darkHtml", floor: 4.5, why: "the breadcrumb trail" },
  { fg: "lightSidebarText", bg: "lightSidebar", floor: 4.5, why: "every sidebar entry, 13px" },
  { fg: "lightSidebarText", bg: "lightSidebarItemActive", floor: 4.5, why: "the same shared-colour constraint" },
  { fg: "lightSidebarText", bg: "lightSidebarItemHover", floor: 4.5, why: "the same colour under the pointer" },
  { fg: "lightSidebarHeading", bg: "lightSidebar", floor: 4.5, why: "the four section headings; at 30% alpha they were 1.80:1" },

  /* ---- Lists: the densest text in the console --------------------- */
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

  /* ---- Records ---------------------------------------------------- */
  { fg: "darkShowTableHeadingText", bg: "darkShowTableHeadingBackground", floor: 4.5, why: "the field-name column" },
  { fg: "darkShowTableBodyText", bg: "darkShowTablesBodyBackground", floor: 4.5, why: "every value on a record page" },
  { fg: "lightShowTableBodyText", bg: "lightShowTablesBodyBackground", floor: 4.5, why: "every value on a record page" },

  /* ---- Fields ----------------------------------------------------- */
  { fg: "darkInputText", bg: "darkInputBackground", floor: 4.5, why: "everything anyone types" },
  {
    fg: "darkInputPlaceholderText",
    bg: "darkInputBackground",
    floor: 4.5,
    why: "a hint, but still read; raising it FURTHER is refused deliberately — a "
      + "placeholder as bright as a typed value makes an empty field look filled, "
      + "which on a withdrawal form is the more expensive mistake",
  },
  { fg: "darkInputBorder", bg: "darkForm", floor: 3, why: "the edge of an empty field has to be findable" },
  { fg: "darkTextLabel", bg: "darkForm", floor: 4.5, why: "every field label" },
  { fg: "lightInputText", bg: "lightInputBackground", floor: 4.5, why: "everything anyone types" },
  { fg: "lightInputBorder", bg: "lightForm", floor: 3, why: "the edge of an empty field has to be findable" },

  /* ---- Buttons ---------------------------------------------------- */
  { fg: "darkButtonsText", bg: "darkPrimary", floor: 4.5, why: "the one primary button" },
  { fg: "lightButtonsText", bg: "lightPrimary", floor: 4.5, why: "the one primary button" },
  {
    fg: "darkCreateViewSaveButtonText",
    bg: "darkCreateViewButtonBackground",
    floor: 4.5,
    why: "Save renders on a secondary fill and must be readable, not just blue",
  },
  { fg: "lightCreateViewSaveButtonText", bg: "lightCreateViewButtonBackground", floor: 4.5, why: "the same button in light" },
  { fg: "darkListViewButtonText", bg: "darkListViewButtonBackground", floor: 4.5, why: "the list toolbar" },
  { fg: "darkListViewButtonTextHover", bg: "darkListViewButtonBackgroundHover", floor: 4.5, why: "the same button under the pointer" },

  /* ---- Destroy, and the modal that asks ---------------------------- */
  {
    fg: "darkAcceptModalConfirmButtonText",
    bg: "darkAcceptModalConfirmButtonBackground",
    floor: 4.5,
    why: "the word on the button that deletes; white on this red is 2.4:1",
  },
  { fg: "darkAcceptModalText", bg: "darkAcceptModalBackground", floor: 4.5, why: "the copy saying what will be destroyed" },
  { fg: "darkAcceptModalCancelButtonText", bg: "darkAcceptModalCancelButtonBackground", floor: 4.5, why: "the way out" },
  { fg: "lightAcceptModalConfirmButtonText", bg: "lightAcceptModalConfirmButtonBackground", floor: 4.5, why: "the same button in light" },

  /* ---- Overlays ---------------------------------------------------- */
  { fg: "darkDropdownOptionsText", bg: "darkDropdownOptionsBackground", floor: 4.5, why: "every option in every select" },
  { fg: "darkDropdownButtonsText", bg: "darkDropdownButtonsBackground", floor: 4.5, why: "the closed select's own value" },
  { fg: "darkTooltipText", bg: "darkTooltipBackground", floor: 4.5, why: "tooltips carry the long form of truncated figures" },
  { fg: "darkToastText", bg: "darkToastBackground", floor: 4.5, why: "the only report a write ever gets" },
  { fg: "darkDialogBodyText", bg: "darkDialogBackgorund", floor: 4.5, why: "dialog copy" },
  { fg: "darkThreeDotsMenuBodyText", bg: "darkThreeDotsMenuBodyBackground", floor: 4.5, why: "the row actions menu" },
  { fg: "darkFiltersHeaderText", bg: "darkFiltersBackgroung", floor: 4.5, why: "the filter panel" },
  { fg: "lightDropdownOptionsText", bg: "lightDropdownOptionsBackground", floor: 4.5, why: "every option in every select" },
  { fg: "lightToastText", bg: "lightToastBackground", floor: 4.5, why: "the only report a write ever gets" },

  /* ---- Progress and login ------------------------------------------ */
  { fg: "darkProgressBarText", bg: "darkHtml", floor: 4.5, why: "the confirmation count; the vendor's #6B7280 here is 3.04:1" },
  { fg: "darkLoginViewTextColor", bg: "darkLoginViewPromptBackground", floor: 4.5, why: "the sign-in form" },
  { fg: "darkLoginViewSubTextColor", bg: "darkLoginViewPromptBackground", floor: 4.5, why: "the sign-in form's secondary copy" },
  { fg: "lightLoginViewTextColor", bg: "lightLoginViewPromptBackground", floor: 4.5, why: "the sign-in form" },

  /* ---- Cards ------------------------------------------------------- */
  { fg: "darkCardTitle", bg: "darkCardBackground", floor: 4.5, why: "card headings" },
  { fg: "darkCardDescription", bg: "darkCardBackground", floor: 4.5, why: "card copy" },
];

/* ------------------------------------------------------------------ */
/* Colour maths. WCAG 2.x, and only what the assertions need.          */
/* ------------------------------------------------------------------ */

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
    // The alpha is read as a whole decimal here. AdminForth's own darkenRGBA
    // reads it with /\d+/g and splits "0.05" into 0 and 05, which is the bug
    // theme.test.ts pins; this function must not reproduce it or the test
    // would agree with the defect.
    a: parts.length > 3 ? Number(parts[3]) : 1,
  };
}

/** Resolve a pair's side: a literal stays itself, a token is looked up. */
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

/**
 * The ratio a reader actually sees.
 *
 * A translucent foreground is composited over its background first. An
 * `opacity:` alias does not blend at build time — the browser composites it —
 * so reading its rgb triple and ignoring the alpha would report the ratio of a
 * colour that never appears on screen. Two of the values in this file are such
 * aliases, and both were defects found exactly this way.
 */
export function contrastRatio(foreground: string, background: string, over?: string): number {
  const backdrop = over === undefined ? undefined : parse(over);
  const bg = flatten(parse(background), backdrop, "background");
  const fg = flatten(parse(foreground), bg, "foreground");
  const lighter = Math.max(luminance(fg), luminance(bg));
  const darker = Math.min(luminance(fg), luminance(bg));
  return (lighter + 0.05) / (darker + 0.05);
}

/**
 * Composite one translucent colour onto what is behind it.
 *
 * A translucent colour with nothing named behind it is refused rather than
 * read raw: the ratio would be arithmetic on a colour no reader ever sees, and
 * a wrong ratio that computes is worse than one that does not, because it
 * ships.
 */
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
