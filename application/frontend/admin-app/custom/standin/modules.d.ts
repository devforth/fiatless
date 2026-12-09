// What only the SPA's build installs, typed as custom/ uses it (spa.ts and its siblings stand in for the rest).
declare module "*.vue" {
  import type { DefineComponent } from "vue";
  const component: DefineComponent<any, any, any>;
  export default component;
}

declare module "qrcode" {
  export function toDataURL(
    text: string,
    options?: { margin?: number; width?: number; color?: { dark?: string; light?: string } },
  ): Promise<string>;
}
