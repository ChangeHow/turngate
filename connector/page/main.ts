import { connectHost } from '@openchamber/sdk';
import { applyHostReady } from '@openchamber/sdk/ui';
import { setupSummary, setTheme } from './summary.js';
import { prependBrand } from './brand.js';
import type { DisplayModel, PagePath, PageResponses, UnknownObject } from '../src/contracts.js';

declare const __ICONS__: Record<'Eye' | 'EyeOff' | 'Pencil' | 'RefreshCw', string>;
declare const __VERSION__: string;

const host = connectHost();
const $ = (id: string) => document.getElementById(id)!;
const main = document.querySelector('main')!;
const showSummary = setupSummary(request, icon);
const compact = new Intl.NumberFormat('en', { notation: 'compact', maximumSignificantDigits: 4 }).format;
let mounted = false;
let lastFailure = '';

function node<T extends keyof HTMLElementTagNameMap>(tag: T, text: string | null, className?: string) {
  const el = document.createElement(tag);
  if (text != null) el.textContent = text;
  if (className) el.className = className;
  return el;
}

async function request<P extends PagePath>(path: P, body: UnknownObject = {}): Promise<PageResponses[P]> {
  try {
    const result = await host.serviceRequest({ method: 'POST', path, body: JSON.stringify(body) });
    if (result.status !== 200) throw Error();
    return JSON.parse(result.body);
  } catch {
    if (path !== '/diagnostics') lastFailure = `panel: ${path} unavailable`;
    throw Error('Service unavailable');
  }
}

const feedback = document.querySelector<HTMLDetailsElement>('#feedback')!;
const report = document.querySelector<HTMLTextAreaElement>('#report')!;
const issue = document.querySelector<HTMLButtonElement>('#issue')!;
const feedbackStatus = $('feedback-status');
const issueURL = 'https://github.com/ChangeHow/turngate/issues/new';
let snapshot = 0;
let manualCopy = false;
feedback.ontoggle = async () => {
  const current = ++snapshot;
  manualCopy = false;
  issue.disabled = true;
  issue.textContent = '复制并打开 Issue';
  report.value = '';
  if (!feedback.open) return;
  feedbackStatus.textContent = '正在读取…';
  const data = await request('/diagnostics').catch(() => null);
  if (snapshot !== current) return;
  const details = data?.instances ? data.report : data ? 'plugin: unavailable' : 'service: unavailable';
  report.value = ['### Turngate 诊断', '```text', `Connector v${__VERSION__} · ${new Date().toISOString()}`,
    lastFailure, details, '```'].filter(Boolean).join('\n');
  feedbackStatus.textContent = '';
  issue.disabled = false;
};

issue.onclick = async () => {
  issue.disabled = true;
  try {
    if (!manualCopy) {
      try {
        await host.writeClipboard(report.value);
        feedbackStatus.textContent = '已复制，请粘贴到 Issue 正文。';
      } catch {
        report.select();
        feedbackStatus.textContent = '请手动复制选中的报告，再打开 Issue。';
        manualCopy = true;
        issue.textContent = '打开 Issue';
        return;
      }
    }
    // The report stays off the URL and out of requests until the user pastes it.
    await host.openUrl(issueURL);
  } catch {
    feedbackStatus.textContent = `请手动打开 ${issueURL}`;
  } finally {
    issue.disabled = false;
  }
};

async function update(path: '/status' | '/refresh' | '/edit', body: UnknownObject = {}) {
  if (main.inert) return;
  main.inert = true;
  main.setAttribute('aria-busy', 'true');
  $('message').textContent = '';
  try {
    const { error, warning, connected, models } = await request(path, body);
    $('message').textContent = error || warning || '';
    if (error) return;
    if (connected && ($('summary').hidden || path === '/refresh')) showSummary();
    $('summary').hidden = !connected;
    $('models').hidden = !connected;
    $('bulk').hidden = !connected;
    $('list').replaceChildren(...models.map(row));
    $('count').textContent = connected ? `${models.filter(m => !m.hidden).length} / ${models.length}` : '';
    if (!models.length) $('list').textContent = '网关尚未配置可用模型。';
  } catch {
    $('message').textContent = '连接服务失败，请检查扩展权限和 OpenCode 状态后刷新。';
  } finally {
    main.inert = false;
    main.setAttribute('aria-busy', 'false');
  }
}

function icon(name: keyof typeof __ICONS__, title: string, click: () => void) {
  const button = node('button', null, 'icon');
  button.type = 'button';
  button.title = title;
  button.setAttribute('aria-label', title);
  button.innerHTML = __ICONS__[name];
  button.onclick = click;
  return button;
}

function row({ id, name, limit, hidden, alias, context }: DisplayModel) {
  const item = node('div', null, 'item');
  const line = node('div', null, 'line');
  const tools = node('div', null, 'tools');
  const label = node('span', alias || name || id, hidden ? 'label dim' : 'label');
  prependBrand(label, id);
  label.title = id;
  tools.append(node('small', `${compact(context || limit.context)} ctx · ${compact(limit.output)} out`),
    icon('Pencil', '编辑模型', () => {
      const open = item.querySelector('.editor');
      if (open) return open.remove();
      const editor = node('div', null, 'editor');
      editor.innerHTML = `<label>显示名称<input maxlength="64" name="alias"></label>
        <label>上下文上限（tokens）<input type="number" name="context"></label>
        <footer><button type="button">恢复默认</button><button type="button" class="apply">应用</button></footer>`;
      const field = editor.querySelector<HTMLInputElement>('[name=context]')!;
      const title = editor.querySelector<HTMLInputElement>('[name=alias]')!;
      Object.assign(field, { min: limit.output, max: limit.context, placeholder: limit.context, value: context ?? '' });
      Object.assign(title, { placeholder: name || id, value: alias || '' });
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

host.onReady(ctx => {
  applyHostReady(ctx, document.documentElement);
  setTheme(ctx.theme.mode);
  if (mounted) return;
  mounted = true;
  $('actions').append(icon('RefreshCw', '刷新模型', () => update('/refresh')));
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
