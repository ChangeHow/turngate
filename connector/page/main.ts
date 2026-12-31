import { connectHost } from '@openchamber/sdk';
import { applyHostReady } from '@openchamber/sdk/ui';
import { setupSummary, setTheme } from './summary.js';
import { reports } from './reports.js';
import { prependBrand } from './brand.js';
import { modelFolds } from './model-folds.js';
import { modelLabel } from '../src/model-label.js';
import type { DisplayModel, PagePath, PageResponses, UnknownObject, Vendor } from '../src/contracts.js';

declare const __ICONS__: Record<'ChevronDown' | 'Download' | 'Eye' | 'EyeOff' | 'Pencil' | 'RefreshCw', string>;

const host = connectHost();
const $ = (id: string) => document.getElementById(id)!;
const modelSection = $('models');
const compact = new Intl.NumberFormat('en', { notation: 'compact', maximumSignificantDigits: 4 }).format;
let mounted = false;

function node<T extends keyof HTMLElementTagNameMap>(tag: T, text: string | null, className?: string) {
  const el = document.createElement(tag);
  if (text != null) el.textContent = text;
  if (className) el.className = className;
  return el;
}

let scope: string | undefined;
async function request<P extends PagePath>(path: P, body: UnknownObject = {}): Promise<PageResponses[P]> {
  const result = await host.serviceRequest({ method: 'POST', path, body: JSON.stringify(body) });
  if (result.status !== 200) throw Error('Service unavailable');
  const data = JSON.parse(result.body) as PageResponses[P] & { scope?: string };
  // Drop cached readings when the gateway pairing changes.
  if (data.scope && scope && data.scope !== scope) {
    document.body.hidden = true;
    location.reload();
    throw Error('Connection changed');
  }
  if (data.scope) scope = data.scope;
  return data;
}

const exportButton = document.querySelector<HTMLButtonElement>('#export')!;
const exportStatus = $('export-status');
exportButton.insertAdjacentHTML('afterbegin', __ICONS__.Download);
exportButton.onclick = async () => {
  exportButton.disabled = true;
  exportStatus.textContent = '正在导出最近 72 小时的日志…';
  try {
    const { file } = await request('/export');
    exportStatus.textContent = `已保存到 OpenChamber 主机：${file}`;
  } catch {
    exportStatus.textContent = '导出失败，请检查扩展服务和下载目录权限。';
  } finally {
    exportButton.disabled = false;
  }
};

let statusTimer: number | undefined;
let statusDelay = 1000;
function followRecovery() {
  statusTimer = window.setTimeout(() => void update('/status'), statusDelay);
  statusDelay = Math.min(8000, statusDelay * 2);
}

async function update(path: '/status' | '/refresh' | '/edit', body: UnknownObject = {}) {
  if (modelSection.inert) return;
  window.clearTimeout(statusTimer);
  modelSection.inert = true;
  modelSection.setAttribute('aria-busy', 'true');
  if (path !== '/status') $('message').textContent = '';
  try {
    const { error, warning, connected, models, retrying } = await request(path, body);
    if (!error && models.length) await folds.ready;
    if (retrying) followRecovery();
    else statusDelay = 1000;
    $('message').textContent = error || warning || '';
    if (error) return;
    $('list').hidden = !connected;
    $('bulk').hidden = !connected;
    $('list').replaceChildren(...groups(models));
    $('count').textContent = connected ? `${models.filter(m => !m.hidden).length} / ${models.length}` : '';
    if (!models.length) $('list').textContent = '网关尚未配置可用模型。';
  } catch {
    if (path === '/edit') $('message').textContent = '保存失败，请检查扩展权限和 OpenCode 状态。';
    else {
      $('message').textContent = '暂时无法连接扩展服务，正在自动重试…';
      followRecovery();
    }
  } finally {
    $('model-loading').hidden = true;
    modelSection.inert = false;
    modelSection.setAttribute('aria-busy', 'false');
  }
}

function icon(name: keyof typeof __ICONS__, title: string, click?: () => void) {
  const button = node('button', null, 'icon');
  button.type = 'button';
  button.title = title;
  button.setAttribute('aria-label', title);
  button.innerHTML = __ICONS__[name];
  if (click) button.onclick = click;
  return button;
}

const titles = { gpt: 'OpenAI', glm: '智谱 GLM', deepseek: 'DeepSeek' };
const vendors = Object.keys(titles) as Vendor[];
let folds: ReturnType<typeof modelFolds>;

function groups(models: DisplayModel[]) {
  const sections = [];
  for (const vendor of vendors) {
    const entries = models.filter(m => m.vendor === vendor);
    if (!entries.length) continue;
    const section = node('section', null, 'provider');
    const heading = node('h3', null);
    const toggle = node('button', titles[vendor]);
    toggle.type = 'button';
    prependBrand(toggle, vendor);
    const arrow = node('span', null, 'chevron');
    arrow.innerHTML = __ICONS__.ChevronDown;
    toggle.append(node('small', `${entries.filter(m => !m.hidden).length} / ${entries.length}`), arrow);
    const list = node('div', null, 'provider-models');
    list.id = `models-${vendor}`;
    folds.bind(vendor, toggle, list);
    list.append(...entries.map(row));
    heading.append(toggle);
    section.append(heading, list);
    sections.push(section);
  }
  return sections;
}

function row(model: DisplayModel) {
  const { id, name, limit, hidden, alias, context } = model;
  const item = node('div', null, 'item');
  const line = node('div', null, 'line');
  const tools = node('div', null, 'tools');
  const label = node('span', modelLabel(id, model), hidden ? 'label dim' : 'label');
  const actions = node('div', null, 'row-actions');
  actions.setAttribute('role', 'group');
  actions.setAttribute('aria-label', `${label.textContent} 操作`);
  tools.append(node('small', `${compact(context || limit.context)} ctx · ${compact(limit.output)} out`), actions);
  actions.append(icon('Pencil', '编辑模型', () => {
      const open = item.querySelector('.editor');
      if (open) return open.remove();
      const editor = node('div', null, 'editor');
      editor.innerHTML = `<label>显示名称<input maxlength="64" name="alias"></label>
        <label>上下文上限（tokens）<input type="number" name="context"></label>
        <footer><button type="button">恢复默认</button><button type="button" class="apply">应用</button></footer>`;
      const field = editor.querySelector<HTMLInputElement>('[name=context]')!;
      const title = editor.querySelector<HTMLInputElement>('[name=alias]')!;
      Object.assign(field, { min: limit.output, max: limit.context, placeholder: limit.context, value: context ?? '' });
      Object.assign(title, { placeholder: modelLabel(id, { name }), value: alias || '' });
      editor.querySelector('button')!.onclick = () => update('/edit', { id, name: '', context: null });
      const apply = () => {
        if (field.reportValidity()) update('/edit', { id, name: title.value, context: field.value ? field.valueAsNumber : null });
      };
      editor.querySelector<HTMLButtonElement>('.apply')!.onclick = apply;
      editor.onkeydown = e => {
        if (e.key === 'Enter' && !e.isComposing && e.target instanceof HTMLInputElement) apply();
      };
      item.append(editor);
    }),
    icon(hidden ? 'EyeOff' : 'Eye', hidden ? '显示' : '隐藏', () => update('/edit', { id, hidden: !hidden })));
  line.append(label, tools);
  item.append(line);
  return item;
}

function setupTabs() {
  const refresh = document.querySelector<HTMLButtonElement>('#refresh')!;
  refresh.innerHTML = __ICONS__.RefreshCw;
  const tabs = [...document.querySelectorAll<HTMLButtonElement>('.tabs [role=tab]')];
  const groups = [setupSummary(request), ...reports(request).map(group => [group])];
  let active = 0;
  let onscreen = false;
  const busy = new Set<number>();
  function sync() {
    groups.forEach((group, i) => {
      const selected = i === active;
      const tab = tabs[i]!;
      tab.tabIndex = selected ? 0 : -1;
      tab.setAttribute('aria-selected', String(selected));
      $(tab.getAttribute('aria-controls')!).hidden = !selected;
      for (const toggle of group) toggle(selected && onscreen && !document.hidden);
    });
    refresh.disabled = busy.has(active);
    refresh.title = `刷新${tabs[active]!.textContent}`;
    refresh.setAttribute('aria-label', refresh.title);
  }
  tabs.forEach((tab, i) => {
    tab.onclick = () => { active = i; sync(); };
    tab.onkeydown = event => {
      if (!['ArrowRight', 'ArrowLeft'].includes(event.key)) return;
      event.preventDefault();
      const next = tabs[(i + tabs.length + (event.key === 'ArrowRight' ? 1 : -1)) % tabs.length]!;
      next.focus();
      next.click();
    };
  });
  refresh.onclick = async () => {
    const index = active;
    busy.add(index);
    sync();
    try {
      await Promise.all([...groups[index]!.map(group => group.refresh()), index === 0 && update('/refresh')]);
    } finally {
      busy.delete(index);
      sync();
    }
  };
  new IntersectionObserver(entries => {
    onscreen = entries.at(-1)!.isIntersecting;
    sync();
  }).observe(document.documentElement);
  document.addEventListener('visibilitychange', sync);
}
host.onReady(ctx => {
  applyHostReady(ctx, document.documentElement);
  setTheme(ctx.theme.mode);
  if (mounted) return;
  mounted = true;
  folds = modelFolds(host.storage, vendors, ctx.features?.deviceStorage);
  setupTabs();
  const hide = node('button', '全部隐藏', 'bulk-action');
  const separator = node('span', '/');
  const show = node('button', '全部显示', 'bulk-action');
  hide.type = show.type = 'button';
  separator.setAttribute('aria-hidden', 'true');
  hide.onclick = () => update('/edit', { id: '*', hidden: true });
  show.onclick = () => update('/edit', { id: '*', hidden: false });
  $('bulk').append(hide, separator, show);
  void update('/status');
});
