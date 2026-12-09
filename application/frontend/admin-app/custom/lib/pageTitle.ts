// AdminForth titles a custom page after its first route param, a record id here; name the tab after the page.
export function setPageTitle(title: string): void {
  document.title = `Fiatless | ${title}`;
}
