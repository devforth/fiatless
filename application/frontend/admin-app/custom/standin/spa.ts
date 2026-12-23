// Stand-ins for the AdminForth SPA modules custom/ imports by name (@/stores/core, @/stores/user, @/utils, @/afcl, @/i18n,
// @/types/Common) and for vue-router, which only the SPA installs: custom/tsconfig.vue.json maps them here for vue-tsc, and the
// mounted tests load them. Each export has the signature AdminForth 4.27 gives it, where custom/ uses it.
import { defineComponent, h, reactive, ref, type PropType } from "vue";
import type { I18n } from "vue-i18n";

// @/types/Common
export type AdminUser = { pk: string | null; username: string; dbUser: any; sessionId?: string; [key: string]: any };
export type AdminForthResourceColumnCommon = { name: string; label?: string; [key: string]: any };
export type AdminForthResourceCommon = {
  resourceId: string;
  label?: string;
  columns: AdminForthResourceColumnCommon[];
  [key: string]: any;
};

// @/stores/core: the session and config a page reads; a test sets them before it mounts.
export const core = reactive({
  adminUser: null as AdminUser | null,
  config: null as Record<string, any> | null,
  record: {} as any,
  resourceById: {} as Record<string, any>,
});
export const useCoreStore = () => core;

// @/stores/user
export const useUserStore = () => ({
  isAuthorized: ref(false),
  authorize() {},
  unauthorize() {},
  async logout() {},
  finishLogin() {},
});

// @/i18n
export const i18nInstance: I18n | null = null;

// @/utils: every call is kept, and the test answers it.
export type AdminForthApiRequest = {
  path: string;
  method: "GET" | "POST" | "PUT" | "DELETE" | "PATCH";
  body?: any;
  headers?: Record<string, string>;
  silentError?: boolean;
  abortSignal?: AbortSignal;
};
export const adminForthApi = {
  calls: [] as AdminForthApiRequest[],
  answer: (_request: AdminForthApiRequest): unknown => undefined,
};
export async function callAdminForthApi(request: AdminForthApiRequest): Promise<any> {
  adminForthApi.calls.push(request);
  return adminForthApi.answer(request);
}

// vue-router: the route a page reads, and where it sent the browser.
export const route = reactive({
  path: "/",
  fullPath: "/",
  hash: "",
  name: undefined as string | undefined,
  params: {} as Record<string, any>,
  query: {} as Record<string, any>,
  meta: {} as Record<string, any>,
});
export const navigations: unknown[] = [];
const router = {
  async push(to: unknown) {
    navigations.push(to);
  },
  // A new query stays on the page and reaches it, as vue-router's does.
  async replace(to: any) {
    navigations.push(to);
    if (to?.query) route.query = to.query;
  },
  resolve(to: string | { path?: string; name?: string }) {
    const path = typeof to === "string" ? to : (to.path ?? "/");
    return {
      path,
      href: path,
      name: typeof to === "string" ? undefined : to.name,
      fullPath: path,
      meta: {} as Record<string, any>,
    };
  },
  back() {},
};
export const useRoute = () => route;
export const useRouter = () => router;
export function onBeforeRouteLeave(_guard: (...args: any[]) => unknown) {}
export const RouterLink = defineComponent({
  name: "RouterLink",
  props: {
    to: {
      type: [String, Object] as PropType<string | { path?: string; query?: Record<string, unknown> }>,
      required: true,
    },
  },
  setup(props, { slots }) {
    return () => h("a", { href: typeof props.to === "string" ? props.to : (props.to.path ?? "") }, slots.default?.());
  },
});

// @/afcl: the props custom/ passes, and the markup a test reads (a button per Dialog button, an input per Input).
export type DialogButton = {
  label: string;
  onclick: (dialog: { hide: () => void }) => void;
  options?: Record<string, any>;
};

export const Dialog = defineComponent({
  name: "Dialog",
  // The real one binds $attrs to its modal, not to the trigger.
  inheritAttrs: false,
  props: {
    header: { type: String, default: "" },
    headerCloseButton: { type: Boolean, default: true },
    buttons: { type: Array as PropType<DialogButton[]>, default: () => [] },
    closeByEsc: { type: Boolean, default: true },
    closeByClickOutside: { type: Boolean, default: true },
    beforeCloseFunction: { type: Function as PropType<(() => void | Promise<void | boolean>) | null>, default: null },
    beforeOpenFunction: { type: Function as PropType<(() => void | Promise<void>) | null>, default: null },
    beforeCancelFunction: { type: Function as PropType<(() => void | Promise<void | boolean>) | null>, default: null },
    askForCloseConfirmation: { type: Boolean, default: false },
    closeConfirmationText: { type: String, default: "" },
    removeFromDomOnClose: { type: Boolean, default: false },
  },
  setup(props, { attrs, slots, expose }) {
    const shown = ref(false);
    const open = async () => {
      await props.beforeOpenFunction?.();
      shown.value = true;
    };
    const close = () => {
      shown.value = false;
    };
    const dialog = { hide: close };
    expose({ open, close, tryToHideModal: close, tryToCancelModal: close });
    return () => [
      slots.trigger ? h("span", { onClick: open }, slots.trigger()) : null,
      shown.value
        ? h("div", { ...attrs, role: "dialog", "aria-label": props.header || undefined }, [
            props.header ? h("h3", props.header) : null,
            slots.default?.(),
            ...props.buttons.map((button) =>
              h(
                "button",
                {
                  type: "button",
                  disabled: Boolean(button.options?.disabled || button.options?.loader),
                  onClick: () => button.onclick(dialog),
                },
                button.label,
              ),
            ),
          ])
        : null,
    ];
  },
});

export const Input = defineComponent({
  name: "Input",
  inheritAttrs: false,
  props: {
    type: { type: String, required: true },
    fullWidth: Boolean,
    modelValue: { type: [String, Number] as PropType<string | number | null>, required: true },
    suffix: String,
    prefix: String,
    readonly: Boolean,
    invalid: Boolean,
    passwordToggle: Boolean,
  },
  emits: ["update:modelValue"],
  setup(props, { attrs, emit, expose }) {
    const input = ref<HTMLInputElement | null>(null);
    expose({ focus: () => input.value?.focus() });
    return () =>
      h("input", {
        ...attrs,
        ref: input,
        type: props.type,
        value: props.modelValue ?? "",
        disabled: props.readonly,
        onInput: (event: Event) => emit("update:modelValue", (event.target as HTMLInputElement).value),
      });
  },
});

type SelectValue = string | number | boolean | null;
export const Select = defineComponent({
  name: "Select",
  props: {
    options: { type: Array as PropType<{ label: string; value: SelectValue }[]>, default: () => [] },
    modelValue: { type: [Array, String, Number, Boolean] as PropType<SelectValue[] | SelectValue>, default: () => [] },
    multiple: Boolean,
    placeholder: { type: String, default: "" },
    readonly: Boolean,
    searchDisabled: Boolean,
    teleportToBody: Boolean,
    teleportToTop: Boolean,
    searchDebounceMs: { type: Number, default: 300 },
    classesForInput: { type: String, default: "" },
    disableTogleOfSelectedItem: Boolean,
  },
  emits: ["update:modelValue", "scroll-near-end", "search"],
  setup(props, { emit }) {
    return () =>
      h(
        "select",
        {
          disabled: props.readonly,
          onChange: (event: Event) =>
            emit("update:modelValue", props.options[(event.target as HTMLSelectElement).selectedIndex]?.value ?? null),
        },
        props.options.map((option) => h("option", { selected: option.value === props.modelValue }, option.label)),
      );
  },
});

export const Button = defineComponent({
  name: "Button",
  props: {
    loader: Boolean,
    disabled: Boolean,
    active: Boolean,
    variant: String,
    size: String,
    iconOnly: Boolean,
    shadow: { type: Boolean, default: true },
  },
  setup(props, { slots }) {
    return () => h("button", { type: "button", disabled: props.disabled || props.loader }, slots.default?.());
  },
});

export const Skeleton = defineComponent({
  name: "Skeleton",
  props: { type: String },
  setup: () => () => h("div", { "aria-hidden": "true" }),
});

export const PieChart = defineComponent({
  name: "PieChart",
  props: {
    data: { type: Array as PropType<{ label: string; amount: number; color?: string }[]>, required: true },
    options: Object,
  },
  setup: () => () => h("div", { "aria-hidden": "true" }),
});
