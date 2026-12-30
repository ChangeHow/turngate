import type { HostClient } from '@openchamber/sdk';
import type { Vendor } from '../src/contracts.js';

export function modelFolds(storage: HostClient['storage'], vendors: Vendor[], device = false) {
  const options = device ? { scope: 'device' as const } : undefined;
  // The panel and full-screen page can change different groups independently.
  const groups = new Map<Vendor, { key: string; folded: boolean; pending: Promise<void> }>();
  const ready = Promise.all(vendors.map(async vendor => {
    const key = `models.folded.${vendor}`;
    const saved = await storage.get(key, options).catch(() => false);
    groups.set(vendor, { key, folded: saved === true, pending: Promise.resolve() });
  }));

  function bind(vendor: Vendor, toggle: HTMLButtonElement, list: HTMLElement) {
    const group = groups.get(vendor)!;
    toggle.setAttribute('aria-controls', list.id);
    function sync() {
      list.hidden = group.folded;
      toggle.setAttribute('aria-expanded', String(!list.hidden));
    }
    sync();
    toggle.onclick = () => {
      group.folded = !group.folded;
      sync();
      // Keep rapid clicks in order and allow in-memory toggles if storage fails.
      const { key, folded } = group;
      group.pending = group.pending.then(() => storage.set(key, folded, options)).catch(() => {});
      return group.pending;
    };
  }
  return { ready, bind };
}
