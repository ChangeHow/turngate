import type { Vendor } from '../src/contracts.js';

declare const __BRAND_ICONS__: Record<Vendor, string>;

// Match the quota label or original model ID, never a user-editable alias.
export function prependBrand(label: HTMLElement, id: string) {
  const vendor = /(?:^|\/)(gpt|glm|deepseek)(?:-|$)/.exec(id.toLowerCase())?.[1] as Vendor | undefined;
  if (!vendor) return;
  const mark = document.createElement('span');
  mark.className = 'brand-icon';
  mark.innerHTML = __BRAND_ICONS__[vendor];
  label.prepend(mark);
}
