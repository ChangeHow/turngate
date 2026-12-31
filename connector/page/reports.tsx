import { useState } from 'react';
import { createRoot } from 'react-dom/client';
import type { PageRequest, ToolDay, Tools, Vendor, Week } from '../src/contracts.js';
import { refreshGroup } from './refresh.js';
import { localDate } from './summary.js';

const compact = new Intl.NumberFormat('en', { notation: 'compact', maximumFractionDigits: 1 });
const names = { gpt: 'GPT', glm: 'GLM', deepseek: 'DeepSeek' };
const metrics = ['缓存命中率', 'TPS', '峰值 QPM', 'TTFT · 中位数'];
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
      {metrics.map((name, k) => {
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

function Distribution({ days, selected, choose, skills = false }: {
  days: ToolDay[]; selected: number; choose: (i: number) => void; skills?: boolean;
}) {
  const [focus, set] = useState('');
  const daily = days.map(d => {
    if (!skills) return new Map(Object.entries(d.calls));
    const counts = new Map(Object.entries(d.skills ?? {}));
    const unknown = (d.calls.skill ?? 0) - sum([...counts.values()]);
    if (unknown) counts.set('未分类', unknown);
    return counts;
  });
  // Keep stack order and colors stable while the selected day's ranking changes.
  const names = [...new Set(daily.flatMap(d => [...d.keys()]))];
  const rows = names.map(name => {
    const values = daily.map(d => d.get(name) ?? 0);
    return { name, values, week: sum(values) };
  }).sort((a, b) => b.week - a.week);
  if (!skills && rows.length > 4) {
    const rest = rows.splice(4);
    rows.push({ name: '其他', values: days.map((_, i) => sum(rest.map(r => r.values[i]!))), week: sum(rest.map(r => r.week)) });
  }
  const ranking = rows.map((r, i) => ({ name: r.name, i, n: selected < 0 ? r.week : r.values[selected]! }))
    .filter(r => r.n).sort((a, b) => b.n - a.n);
  const total = sum(ranking.map(r => r.n));
  const available = selected < 0 ? days.some(d => d.complete) : days[selected]!.complete > 0;
  const title = skills ? 'Skill 调用' : '工具调用';
  const focused = ranking.find(r => r.name === focus)?.i ?? -1;
  return <section aria-label={title}>
    <div className="line"><h2>{title} {available ? `${total.toLocaleString()} 次` : '—'}</h2>
      <small>{!skills && '全部设备 · '}{selected < 0 ? '近 7 天' : days[selected]!.date}</small></div>
    <Bars dates={days.map(d => d.date)} columns={days.map((d, i) => !d.complete ? [null] :
      rows.length ? rows.map(r => r.values[i]!) : [0])} unit={`次${title}`} selected={selected} choose={choose} focus={focused}/>
    <div className={skills ? 'skill-list' : 'legend'}>
      {ranking.map(({ name, n, i }) => <button key={name} className="bulk-action" aria-pressed={focused === i}
        onClick={() => set(focused === i ? '' : name)}>
        <span><i style={{ background: color(i) }}/>{!skills && name === 'other' ? '其他工具' : name}</span>
        {skills && <span className="track"><span style={{ width: `${100 * n / ranking[0]!.n}%`, background: color(i) }}/></span>}
        <small>{n.toLocaleString()}</small>
      </button>)}
    </div>
  </section>;
}

function ToolActivity({ days, unsaved }: { days: ToolDay[]; unsaved: boolean }) {
  const [date, select] = useState('');
  const selected = days.findIndex(d => d.date === date);
  const choose = (i: number) => select(i === selected ? '' : days[i]!.date);
  return <>
    {unsaved && <p role="status">Host 有用量尚未保存</p>}
    <Distribution days={days} selected={selected} choose={choose}/>
    <Distribution days={days} selected={selected} choose={choose} skills/>
  </>;
}

function Loading({ week }: { week: boolean }) {
  const bars = <div className="bars">{Array.from({ length: 7 }, (_, i) =>
    <div key={i}><small className="placeholder"/><span className="plot"><span/></span><small>{i === 6 ? '今天' : localDate(i - 6).slice(-2)}</small></div>)}</div>;
  return <div className="skeleton" aria-busy="true" aria-label="正在读取">
    {week ? <>
      {bars}
      <div className="tabs vendors">{Object.values(names).map(name => <button disabled key={name}>{name} <span className="placeholder"/></button>)}</div>
      <div className="bento">{metrics.map(name => <article key={name} className="quota">
        <small>{name}</small><div className="windows"><div className="value"><span className="placeholder"/></div></div>
        <svg viewBox="0 0 140 40"/>
      </article>)}</div>
    </> : [0, 1].map(i => <section key={i}>
      <div className="line"><h2>{i ? 'Skill 调用' : '工具调用'} <span className="placeholder"/></h2><small>{i === 0 && '全部设备 · '}近 7 天</small></div>
      {bars}
      <div className={i ? 'skill-list' : 'legend'}>{Array.from({ length: i ? 3 : 5 }, (_, j) =>
        <span className="placeholder" key={j}/>)}</div>
    </section>)}
  </div>;
}

export function reports(request: PageRequest) {
  return (['week', 'tools'] as const).map(id => {
    const root = createRoot(document.getElementById(id)!);
    let saved: Week | Tools | undefined;
    let time = '';
    function render(failed: boolean) {
      root.render(<>
        {failed && <div className="notice" role="status"><small>{saved ? `暂未更新 · 数据截至 ${time}` : '数据暂不可用'}</small>
          <button className="bulk-action" onClick={() => group.refresh()}>重试</button></div>}
        {saved ? 'days' in saved ? <Report {...saved}/> :
          <ToolActivity days={saved.tools!} unsaved={saved.unsaved}/> : !failed && <Loading week={id === 'week'}/>}
      </>);
    }
    const group = refreshGroup([], 30000, async () => {
      if (!saved) render(false);
      const result = await request(`/${id}` as const).catch(() => null);
      if (!result || ('days' in result ? !result.days : !result.tools)) return render(true);
      saved = result;
      time = new Date().toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' });
      render(false);
    }, true);
    return group;
  });
}
