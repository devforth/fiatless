// Stand-in for the AdminForth SPA's @/websocket (see spa.ts): a subscription that never fires.
export const subscribed: string[] = [];

export default {
  subscribe(topic: string, _callback: (data: any) => void): () => void {
    subscribed.push(topic);
    return () => {};
  },
  unsubscribeByPrefix(_prefix: string): void {},
};
