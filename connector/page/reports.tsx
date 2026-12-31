import { useState } from 'react';
import { createRoot } from 'react-dom/client';
import type { PageRequest, Skills, ToolDay, Tools, Vendor, Week } from '../src/contracts.js';
import { refreshGroup } from './refresh.js';

const compact = new Intl.NumberFormat('en', { notation: 'compact', maximumFractionDigits: 1 });
const names = { gpt: 'GPT', glm: 'GLM', deepseek: 'DeepSeek' };
// The SDK sets color-scheme on the document when the host switches themes.
const vendorColors = {
  gpt: 'light-dark(#05a27c, #008768)',
  glm: 'light-dark(#896efa, #7559df)',
  deepseek: 'light-dark(#e96c18, #ca560a)',
};
const palette = [
  ...Object.values(vendorColors),
  'light-dark(#159ad5, #007fb7)', 'light-dark(#e85090, #c63c75)',
  'light-dark(#8b980a, #798507)', 'light-dark(#b95dd4, #a34bbd)',
  'light-dark(#c68219, #ae7119)', 'light-dark(#7289ae, #5a749a)',
  'light-dark(#f15352, #cd3e40)',
];
const color = (i: number) => palette[i] ?? `hsl(${i * 137.5 % 360} 60% var(--chart-lightness))`;
const sum = (a: number[]) => a.reduce((n, v) => n + v, 0);

function Bars({ dates, columns, selected, choose, focus = -1, unit = 'Token', colors }: {
  colors?: string[];
  dates: string[]; columns: (number | null)[][]; selected?: number; choose?: (i: number) => void; focus?: number; unit?: string;
}) {
  const totals = columns.map(column => sum(column.map(v => v ?? 0)));
  const max = Math.max(1, ...totals);
  return <div className="bars">{columns.map((column, i) => {
    const date = dates[i]!;
    const total = column.every(v => v == null) ? '—' : compact.format(totals[i]!);
    const content = <>
      {choose && <small>{total}</small>}
      <span className="plot">{column.map((value, j) => <span key={j} style={{
        height: `${100 * (value ?? 0) / max}%`, background: colors?.[j] ?? color(j), opacity: focus < 0 || focus === j ? 1 : .18,
      }}/>)}</span>
      <small>{i === 6 ? '今天' : date.slice(-2)}</small>
    </>;
    return choose ? <button key={date} aria-pressed={selected === i} onClick={() => choose(i)}
      aria-label={`${date} · ${total} ${unit}`}>{content}</button> : <div key={date}>{content}</div>;
  })}</div>;
}

function Trend({ values, selected }: { values: (number | null)[]; selected: number }) {
  const valid = values.filter(v => v !== null);
  if (!valid.length) return <small>暂无数据</small>;
  const low = Math.min(...valid);
  const range = Math.max(...valid) - low;
  const y = (v: number) => range ? 34 - 28 * (v - low) / range : 20;
  return <svg viewBox="0 0 140 40" aria-label="近七日趋势">{values.map((v, i) => {
    if (v === null) return null;
    const prev = values[i - 1], x = 4 + i * 22;
    return <g key={i}>
      {prev != null && <line x1={x - 22} y1={y(prev)} x2={x} y2={y(v)} stroke="currentColor" strokeWidth="1.8"/>}
      <circle cx={x} cy={y(v)} r={i === selected ? 3 : 1.4} fill="currentColor"/>
    </g>;
  })}</svg>;
}

function Report({ days, unsaved }: Week) {
  const [date, select] = useState('');
  const [vendor, change] = useState<Vendor>('gpt');
  if (!days) return null;
  const vendors = (Object.keys(names) as Vendor[]).filter(v => days.some(d => d.vendors[v]));
  const current = vendors.includes(vendor) ? vendor : vendors[0];
  if (!current) return <p>近七天暂无调用记录</p>;
  const index = days.some(d => d.date === date) ? days.findIndex(d => d.date === date) : 6;
  return <>
    {unsaved && <small>统计尚未写入磁盘</small>}
    <Bars dates={days.map(d => d.date)} columns={days.map(d => vendors.map(v => d.vendors[v]?.tokens ?? null))}
      colors={vendors.map(v => vendorColors[v])} selected={index} choose={i => select(days[i]!.date)}/>
    <div className="tabs vendors" role="tablist" aria-label="厂商">{vendors.map(v => {
      const value = days[index]!.vendors[v]?.tokens;
      return <button key={v} role="tab" aria-selected={current === v} onClick={() => change(v)}
        style={current === v ? { boxShadow: `inset 0 -2px ${vendorColors[v]}` } : undefined}>
        <i style={{ background: vendorColors[v] }}/>{names[v]} {value == null ? '—' : compact.format(value)}
      </button>;
    })}</div>
    <div className="bento" role="tabpanel" aria-label={`${names[current]} ${days[index]!.date}`}>
      {['缓存命中率', 'TPS', '峰值 QPM', 'TTFT · 中位数'].map((name, k) => {
        const values = days.map(d => d.vendors[current]?.metrics[k] ?? null);
        const v = values[index];
        return <article className="quota" key={name}>
          <small>{name}</small>
          <div className="windows"><div className="value">{v == null ? '—' : +v.toFixed(1)}
            {v != null && <small>{['%', ' tok/s', '', ' ms'][k]}</small>}</div></div>
          <div style={{ color: vendorColors[current] }}><Trend values={values} selected={index}/></div>
        </article>;
      })}
    </div>
  </>;
}

function ToolActivity({ days, unsaved }: { days: ToolDay[]; unsaved: boolean }) {
  const [date, select] = useState('');
  const [field, group] = useState<'calls' | 'models'>('calls');
  const selected = days.findIndex(d => d.date === date);
  const range = selected < 0 ? days : [days[selected]!];
  const totals = (key: keyof Omit<ToolDay, 'date' | 'models' | 'calls'>) => sum(range.map(d => d[key]));
  const names = [...new Set(days.flatMap(d => Object.keys(d[field])))];
  const value = (d: ToolDay, name: string) => Object.hasOwn(d[field], name) ? d[field][name]! : 0;
  const rows = names.map(name => ({ name, n: sum(range.map(d => value(d, name))) })).sort((a, b) => b.n - a.n);
  const total = sum(rows.map(r => r.n));
  const complete = totals('complete');
  return <>
    {unsaved && <p role="status">Host 有用量尚未保存</p>}
    <section>
      <div className="line"><h2>工具发起 {complete ? total.toLocaleString() : '—'} 次</h2>
        <small>全部设备 · {selected < 0 ? '近 7 天' : date}</small></div>
      <Bars dates={days.map(d => d.date)} columns={days.map(d => !d.complete ? [null] :
        rows.length ? rows.map(r => value(d, r.name)) : [0])} unit="次" selected={selected}
        choose={i => select(i === selected ? '' : days[i]!.date)}/>
      <small>{selected < 0 ? '点日期查看当天' : '再点选中日期返回近 7 天'} · 仅统计完整请求</small>
      <div className="bento">
        <div className="quota"><small>含工具的请求</small><h2>{complete ? totals('withTools') : '—'}</h2></div>
        <div className="quota"><small>其中发起多次</small><h2>{complete ? totals('multiple') : '—'}</h2></div>
      </div>
      <details><summary>完整采集 {complete} / {totals('requests')} 次请求</summary>
        <small>部分 {totals('partial')} · 不可用 {totals('unavailable')} · 不支持 {totals('unsupported')} · 待处理 {totals('pending')} · 未采集 {totals('untracked')}</small>
      </details>
    </section>
    <div className="tabs">
      <button aria-pressed={field === 'calls'} onClick={() => group('calls')}>工具排行</button>
      <button aria-pressed={field === 'models'} onClick={() => group('models')}>模型分布</button>
    </div>
    {!total && <p>{complete ? '完整请求中没有工具调用' : '所选时段暂无完整采集的请求'}</p>}
    {rows.map(({ name, n }, i) => n > 0 && <div key={name} className="line item">
      <span className="label"><i style={{ background: color(i) }}/>{name}</span>
      <small>{n.toLocaleString()} 次 · {(n * 100 / total).toFixed(1)}%</small>
    </div>)}
    <p><small>按模型发起次数统计，执行结果未知。execute 只计外层。Skill 成功加载见「Agent 活动」。</small></p>
  </>;
}

function Activity({ skills, sessions, dates }: Skills) {
  const [focus, set] = useState('');
  const rows = (skills ?? []).map(s => ({ ...s, total: sum(s.daily) })).sort((a, b) => b.total - a.total);
  const total = sum(rows.map(r => r.total));
  if (!total) return <p>当前 OpenChamber 实例暂无 Skill 加载记录</p>;
  return <>
    <Bars dates={dates} columns={dates.map((_, i) => rows.map(r => r.daily[i]!))} focus={rows.findIndex(r => r.name === focus)}/>
    <div className="line"><small>Skill · 近 7 天</small><small>次数 · 占比 · 较上周</small></div>
    {rows.map(({ name, previous, total: n, sessions: count }, i) => {
      const diff = previous ? Math.round((n / previous - 1) * 100) : 0;
      return <div className="item" key={name}>
        <button className="line bulk-action" aria-expanded={name === focus} onClick={() => set(name === focus ? '' : name)}>
          <span className="label"><i style={{ background: color(i) }}/>{name}</span>
          <small>{n} · {Math.round(100 * n / total)}% · {previous == null ? '—' : previous ? `${diff > 0 ? '+' : ''}${diff}%` : '新增'}</small>
        </button>
        {name === focus && <small>覆盖 {count} / {sessions} 个使用工具的会话</small>}
      </div>;
    })}
    <small>当前 OpenChamber 实例 · 仅统计本次运行期间的成功加载</small>
  </>;
}

export function reports(request: PageRequest) {
  return (['week', 'tools', 'skills'] as const).map(id => {
    const root = createRoot(document.getElementById(id)!);
    let saved: Week | Tools | Skills | undefined;
    let time = '';
    function render(failed: boolean) {
      root.render(<>
        {failed && <div className="notice" role="status"><small>{saved ? `暂未更新 · 数据截至 ${time}` : id === 'skills' ? 'Skill 统计暂不可用' : '数据暂不可用'}</small>
          <button className="bulk-action" onClick={() => group.refresh()}>重试</button></div>}
        {saved ? 'days' in saved ? <Report {...saved}/> : 'tools' in saved ?
          <ToolActivity days={saved.tools!} unsaved={saved.unsaved}/> : <Activity {...saved}/> : !failed && <p>正在读取…</p>}
      </>);
    }
    const group = refreshGroup([], 30000, async () => {
      if (!saved) render(false);
      const result = await request(`/${id}` as const).catch(() => null);
      if (!result || ('days' in result ? !result.days : 'tools' in result ? !result.tools : !result.skills)) return render(true);
      saved = result;
      time = new Date().toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' });
      render(false);
    }, true);
    return group;
  });
}
