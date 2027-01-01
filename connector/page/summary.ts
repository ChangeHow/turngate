import { createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { CalendarHeatmap, type CalendarCell, type CalendarDay, type CalendarHeatmapProps } from '@thilakbhat/heatmap-ui';
import '@thilakbhat/heatmap-ui/styles.css';
import { prependBrand } from './brand.js';
import { refreshGroup } from './refresh.js';
import type { Activity, Quota, Today, PageRequest, PageResponses } from '../src/contracts.js';

const $ = (id: string) => document.getElementById(id)!;
const chart = createRoot($('calendar'));
const weekdayWidth = 34;
const minCell = 15;
const weekSteps = [53, 48, 44, 40, 36, 32, 28, 24, 20, 16, 12];
let width = $('calendar').getBoundingClientRect().width;
new ResizeObserver(([entry]) => {
  const next = entry?.contentRect.width;
  if (!next || next === width) return;
  width = next;
  renderChart();
}).observe($('calendar'));
const colors = [1, 2, 3, 4].map(level => `var(--activity-${level})`);
const compact = new Intl.NumberFormat('en', { notation: 'compact', maximumFractionDigits: 2 });
// The Host supplies the authoritative dates once the report arrives.
export function localDate(offset = 0) {
  const date = new Date();
  date.setDate(date.getDate() + offset);
  return [date.getFullYear(), String(date.getMonth() + 1).padStart(2, '0'), String(date.getDate()).padStart(2, '0')].join('-');
}
function describe(day: CalendarCell) {
  if (!day.known) return `${day.date} · 暂无数据`;
  const tokens = typeof day.meta === 'string' ? day.meta : '— Token';
  const calls = day.value < 1000 ? day.value : `${+(day.value / 1000).toFixed(2)}k`;
  return `${day.date} · ${calls} 次调用\n${tokens}`;
}
let values: CalendarDay[] = [];
let theme: string;

export function setTheme(mode: string) {
  if (theme === mode) return;
  theme = mode;
  renderChart();
}

function weeksForWidth(available: number) {
  for (const weeks of weekSteps) {
    const gap = Math.min(3, Math.floor(available / (weeks * 4)));
    const cellSize = (available - (weeks - 1) * gap) / weeks;
    if (cellSize >= minCell) return weeks;
  }
  return weekSteps.at(-1)!;
}

function renderChart() {
  if (width <= weekdayWidth || !theme) return;
  const loading = $('calendar').getAttribute('aria-busy') === 'true';
  if (!values.length && !loading) {
    chart.render(null);
    return;
  }
  // An empty calendar still has weeks. Until the Host supplies its date,
  // let the library mark every slot as unknown instead of inventing zeroes.
  const to = values.at(-1)?.date ?? localDate();
  const available = width - weekdayWidth;
  const weeks = weeksForWidth(available);
  const gap = Math.min(3, Math.floor(available / (weeks * 4)));
  const cellSize = (available - (weeks - 1) * gap) / weeks;
  const props: CalendarHeatmapProps & { 'data-heatmap-theme': string; style: { '--weekday-width': string } } = {
    values, to, today: to, weeks, cellSize, gap, overflow: 'visible',
    showWeekdayLabels: true, style: { '--weekday-width': `${weekdayWidth}px` },
    colors, emptyColor: 'var(--activity-empty)', unknownOpacity: 0.7, 'data-heatmap-theme': theme,
    showLegend: true, legendLabels: { less: '少', more: '多', unknown: '暂无数据' },
    unitLabel: '次调用', tooltip: describe, cellLabel: describe,
  };
  chart.render(createElement(CalendarHeatmap, props));
}

function calendar({ days }: Activity) {
  $('calendar').removeAttribute('aria-busy');
  if (!days) {
    if (!values.length) renderChart();
    return;
  }
  values = days.map(({ date, value, known, tokens, measured }) => ({
    date, value, known,
    meta: tokens === null ? 'Token 未计量' : `${compact.format(tokens)} Token` +
      (measured === undefined ? '' : `\n已计量 ${measured}/${value} 次`),
  }));
  renderChart();
}

function placeholder() {
  const span = document.createElement('span');
  span.className = 'placeholder';
  return span;
}

function metric(label: string, value?: string | null, unit?: string) {
  const item = document.createElement('div');
  const title = document.createElement('small');
  title.textContent = label;
  const text = document.createElement('div');
  text.className = 'value';
  if (value === undefined) text.append(placeholder());
  else text.textContent = value ?? '—';
  if (unit) {
    const suffix = document.createElement('small');
    suffix.textContent = unit;
    text.append(' ', suffix);
  }
  item.append(title, text);
  return item;
}

function todayStat(label: string, value?: string | null, unit?: string, sub?: string) {
  const item = document.createElement('div');
  const title = document.createElement('small');
  title.className = 'stat-label';
  title.textContent = label;
  const text = document.createElement('div');
  text.className = 'value';
  if (value === undefined) text.append(placeholder());
  else text.textContent = value ?? '—';
  if (unit) {
    const suffix = document.createElement('small');
    suffix.textContent = unit;
    text.append(' ', suffix);
  }
  item.append(title, text);
  if (sub) {
    const note = document.createElement('div');
    note.className = 'stat-sub';
    note.textContent = sub;
    item.append(note);
  }
  return item;
}

function period(vendor: string, name: string, remaining: number, resetAt?: number) {
  const label = name === 'weekly' ? '每周' : name.replace(/^(\d+)h$/, '$1 小时');
  const item = metric(`${label}剩余`, `${+remaining.toFixed(1)}%`);
  const bar = document.createElement('progress');
  bar.max = 100;
  bar.value = remaining;
  bar.setAttribute('aria-label', `${vendor} ${label}剩余额度`);
  item.append(bar);
  if (resetAt) {
    const time = document.createElement('small');
    time.textContent = new Date(resetAt).toLocaleString('zh-CN', {
      month: 'numeric', day: 'numeric', hour: '2-digit', minute: '2-digit',
    }) + ' 重置';
    item.append(time);
  }
  return item;
}

function quotaCard({ label, windows, status }: Quota | { label: string; windows: string[]; status: 'loading' }) {
  const card = document.createElement('article');
  card.className = 'quota';
  const title = document.createElement('h3');
  title.textContent = label;
  prependBrand(title, label);
  const items = document.createElement('div');
  items.className = 'windows';
  card.append(title, items);
  if (Array.isArray(windows)) {
    for (const name of windows) {
      const item = metric(name);
      if (name === '账户余额') card.classList.add('balance');
      else {
        const bar = document.createElement('div');
        bar.className = 'pending-progress';
        const reset = document.createElement('small');
        reset.append(placeholder());
        item.append(bar, reset);
      }
      items.append(item);
    }
    if (windows.length > 1) card.classList.add('wide');
    return card;
  }
  if (status !== 'ok') {
    const note = document.createElement('small');
    note.textContent = status === 'unsupported' ? '暂不支持额度查询' : '额度暂不可用';
    items.append(note);
    return card;
  }
  for (const [key, span] of Object.entries(windows)) {
    const name = key.slice('quota_'.length);
    if (span.valueLabel) {
      const [amount] = span.valueLabel.split(' ');
      items.append(metric('账户余额', amount, name));
      card.classList.add('balance');
    }
    if (span.usedPercent != null) {
      items.append(period(label, name, 100 - span.usedPercent, span.resetAt));
    }
  }
  if (items.childElementCount > 1) card.classList.add('wide');
  return card;
}

function limits({ quotas }: PageResponses['/quotas']) {
  $('quotas').removeAttribute('aria-busy');
  $('quotas').replaceChildren(...quotas.map(quotaCard));
  if (!quotas.length) $('quotas').textContent = '额度暂不可用';
}

function statistics({ today, unsaved }: Today) {
  $('today').removeAttribute('aria-busy');
  $('plan').textContent = unsaved ? '统计尚未写入磁盘' : '';
  const stats = document.createElement('div');
  stats.className = 'stats';
  if (today) {
    const { Calls, Failures, Interrupted, Measured, Input, Output, Cached } = today;
    const measured = Measured > 0 || !Calls;
    const failures = `${Failures} 失败${Interrupted ? `（${Interrupted} 中断）` : ''}`;
    stats.append(
      todayStat('今日调用', `${Calls}`, '次', failures),
      todayStat('今日 Token', measured ? compact.format(Input + Output) : null, undefined,
        measured ? `↑ ${compact.format(Input)} · ↓ ${compact.format(Output)}` : undefined),
      todayStat('缓存命中率', measured && Input && Cached ? `${(100 * Cached / Input).toFixed(2)}%` : '—', undefined,
        measured ? `${compact.format(Cached)} Token` : undefined),
      todayStat('已计量调用', `${Measured}`, '次', `共 ${Calls} 次`),
    );
  } else stats.textContent = '今日用量不可用';
  $('today').replaceChildren(stats);
}

$('quotas').append(
  quotaCard({ label: 'GPT', windows: ['每周剩余'], status: 'loading' }),
  quotaCard({ label: 'GLM', windows: ['5 小时剩余', '每周剩余'], status: 'loading' }),
  quotaCard({ label: 'DeepSeek', windows: ['账户余额'], status: 'loading' }),
);
$('today').firstElementChild!.append(...['今日调用', '今日 Token', '缓存命中率', '已计量调用'].map(label => todayStat(label)));
prependBrand($('model-loading').querySelector('h3')!, 'gpt');
setTheme(matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');

export function setupSummary(request: PageRequest) {
  const usage = refreshGroup([], 30_000, async initial => {
    const result = await request('/activity', { reuse: initial }).catch(() => null);
    calendar(result ?? { days: null });
    if (result?.summary.today || !values.length) statistics(result?.summary ?? { today: null, unsaved: false });
    else $('plan').textContent = '暂未更新';
    return result?.ageMs;
  }, true);
  const quota = refreshGroup([], 300_000, async initial => {
    const result = await request('/quotas', { reuse: initial }).catch(() => null);
    const failed = !result || result.quotas.length > 0 && result.quotas.every(q => q.status === 'unavailable');
    if (!failed || $('quotas').hasAttribute('aria-busy') || !$('quotas').childElementCount) limits(result ?? { quotas: [] });
    $('quota-title').textContent = failed ? '厂商额度 · 暂未更新' : '厂商额度';
    return result?.ageMs;
  }, true);
  return [usage, quota];
}
