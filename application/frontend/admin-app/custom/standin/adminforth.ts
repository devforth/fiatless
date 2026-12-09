// Stand-in for the AdminForth SPA's @/adminforth (see spa.ts): every alert is kept, confirm answers what a test set.
export type AlertParams = {
  message?: string;
  messageHtml?: string;
  variant?: "success" | "danger" | "warning" | "info";
  timeout?: number | "unlimited";
  buttons?: { value: any; label: string }[];
};
export type ConfirmParams = {
  message?: string;
  title?: string;
  yes?: string;
  no?: string;
  dangerous?: boolean;
  [key: string]: any;
};

export const alerts: AlertParams[] = [];
export const confirmations = { asked: [] as ConfirmParams[], answer: true };
export const badges = { refreshed: 0 };

const adminforth = {
  alert(params: AlertParams): void {
    alerts.push(params);
  },
  async confirm(params: ConfirmParams): Promise<boolean> {
    confirmations.asked.push(params);
    return confirmations.answer;
  },
  menu: {
    async refresh() {},
    refreshMenuBadges() {
      badges.refreshed += 1;
    },
  },
  list: {
    async refresh() {
      return {};
    },
    async silentRefresh() {
      return {};
    },
    closeThreeDotsDropdown() {},
  },
  show: { async refresh() {} },
};

export const useAdminforth = () => adminforth;
export default adminforth;
