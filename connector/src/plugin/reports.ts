import type { Tools, UnknownObject } from '../contracts.js';

const defaultLimit = 7;
const maxLimit = 30;

export const pageProperties = {
  offset: { type: 'integer', minimum: 0, description: 'Zero-based row offset. Use nextOffset from the previous page.' },
  limit: { type: 'integer', minimum: 1, maximum: maxLimit, default: defaultLimit },
};

export function paginate<T>(rows: readonly T[] | null, input?: UnknownObject) {
  const offset = typeof input?.offset === 'number' && Number.isSafeInteger(input.offset) && input.offset >= 0 ? input.offset : 0;
  const limit = typeof input?.limit === 'number' && Number.isInteger(input.limit)
    ? Math.max(1, Math.min(maxLimit, input.limit)) : defaultLimit;
  const items = rows?.slice(offset, offset + limit) ?? null;
  const end = offset + (items?.length ?? 0);
  return {
    items,
    page: { offset, limit, total: rows?.length ?? null, nextOffset: rows && end < rows.length ? end : null },
  };
}

export const activityProperties = {
  ...pageProperties,
  breakdown: {
    type: 'string', enum: ['coverage', 'tools', 'models', 'skills'], default: 'coverage',
    description: 'Choose daily request coverage or individual tool, model, or Skill counts.',
  },
};

export function agentActivity({ tools, unsaved }: Tools, input?: UnknownObject) {
  const days = tools?.toReversed();
  const breakdown = input?.breakdown;
  if (breakdown === 'tools' || breakdown === 'models' || breakdown === 'skills') {
    const rows = days?.flatMap(day =>
      Object.entries((breakdown === 'tools' ? day.calls : day[breakdown]) ?? {})
        .sort(([left, a], [right, b]) => b - a || left.localeCompare(right))
        .map(([name, count]) => ({ date: day.date, name, count })));
    return { ...paginate(rows ?? null, input), breakdown, unsaved };
  }
  const rows = days?.map(({ calls, models, skills, ...day }) => day);
  return { ...paginate(rows ?? null, input), breakdown: 'coverage', unsaved };
}
