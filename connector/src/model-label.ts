import type { DisplayModel } from './contracts.js';

export function modelLabel(id: string, model?: Pick<DisplayModel, 'alias' | 'name'>): string {
  const alias = model?.alias?.trim();
  const name = model?.name.trim();
  if (alias && alias !== id) return alias;
  if (name && name !== id) return name;
  return '名称不可用';
}
