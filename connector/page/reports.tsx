import { useState } from 'react';
import { createRoot } from 'react-dom/client';
import type { PageRequest, ToolDay, Tools, Vendor, Week } from '../src/contracts.js';
import { refreshGroup } from './refresh.js';
import { localDate } from './summary.js';
import { DailyDetails, Indicators } from './usage-detail.js';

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

function Report({ data: { days, unsaved, separate }, request, active, revision }: {
  data: Week; request: PageRequest; active: boolean; revision: number;
}) {
  const [date, select] = useState('');
  const [vendor, change] = useState<Vendor>('gpt');
  const [hours, setHours] = useState<6 | 24>(6);
  if (!days) return null;
  const vendors = (Object.keys(names) as Vendor[]).filter(v => days.some(d => d.vendors[v]));
  const index = days.some(d => d.date === date) ? days.findIndex(d => d.date === date) : 6;
  const day = days[index]!;
  const available = vendors.filter(v => (day.vendors[v]?.tokens ?? 0) > 0);
  const current = available.includes(vendor) ? vendor : available[0];
  return <>
    {unsaved && <small>统计尚未写入磁盘</small>}
    <Bars dates={days.map(d => d.date)} columns={days.map(d => vendors.map(v => d.vendors[v]?.tokens ?? null))}
      colors={vendors.map(v => vendorColors[v])} selected={index} choose={i => select(days[i]!.date)}/>
    {current ? <>
      <div className="tabs vendors" role="tablist" aria-label="厂商">{available.map(v =>
        <button key={v} role="tab" aria-selected={current === v} onClick={() => change(v)}
          style={current === v ? { boxShadow: `inset 0 -2px ${vendorColors[v]}` } : undefined}>
          <i style={{ background: vendorColors[v] }}/>{names[v]}
        </button>)}</div>
      <div role="tabpanel" aria-label={`${names[current]} ${day.date}`}>
        {separate ? <DailyDetails key={`${day.date}/${current}`} request={request} date={day.date} vendor={current}
          color={vendorColors[current]} active={active} revision={revision} hours={hours} setHours={setHours}/> :
          <><Indicators summary={day.vendors[current] ?? null} median={null}/>
            <small>当前 Host 不提供分时趋势和模型明细。</small></>}
      </div>
    </> : <p role="status">当日暂无已计量用量</p>}
  </>;
}

function Distribution({ days, selected, choose, skills = false }: {
  days: ToolDay[]; selected: number; choose: (i: number) => void; skills?: boolean;
}) {
  const [focus, set] = useState('');
  const daily = days.map(d => {
    if (!skills) return new Map(Object.entries(d.calls));
    const counts = new Map(Object.entries(d.skills ?? {}));
    const resolved = sum([...counts.values()]);
    const total = d.calls.skill ?? 0;
    if (d.skillNamesRecorded === undefined) {
      if (total > resolved) counts.set('名称不可用', total - resolved);
    } else {
      if (d.skillNamesRecorded > resolved) counts.set('待恢复名称', d.skillNamesRecorded - resolved);
      if (total > d.skillNamesRecorded) counts.set('未采集名称', total - d.skillNamesRecorded);
    }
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
      <small>全部设备 · {selected < 0 ? '近 7 天' : days[selected]!.date}</small></div>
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
  // Follow the Host's current day by default; null shows the seven-day total.
  const [date, select] = useState<string | null>();
  const today = days.length - 1;
  const selected = date === undefined ? today : days.findIndex(d => d.date === date);
  function choose(i: number) {
    if (i === selected) select(null);
    else select(i === today ? undefined : days[i]!.date);
  }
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
      <div className="line"><h2>{i ? 'Skill 调用' : '工具调用'} <span className="placeholder"/></h2><small>全部设备 · 今天</small></div>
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
    let active = false;
    let revision = 0;
    let failed = false;
    function render() {
      root.render(<>
        {failed && <div className="notice" role="status"><small>{saved ? `暂未更新 · 数据截至 ${time}` : '数据暂不可用'}</small>
          <button className="bulk-action" onClick={() => group.refresh()}>重试</button></div>}
        {saved ? 'days' in saved ? <Report data={saved} request={request} active={active} revision={revision}/> :
          <ToolActivity days={saved.tools!} unsaved={saved.unsaved}/> : !failed && <Loading week={id === 'week'}/>}
      </>);
    }
    const group = refreshGroup([], 30000, async () => {
      if (!saved) render();
      const result = await request(`/${id}` as const).catch(() => null);
      revision++;
      failed = !result || ('days' in result ? !result.days : !result.tools);
      if (failed || !result) return render();
      saved = result;
      time = new Date().toLocaleTimeString('zh-CN', { hour: '2-digit', minute: '2-digit' });
      render();
    }, true);
    if (id !== 'week') return group;
    return Object.assign((visible: boolean) => {
      if (active !== visible) {
        active = visible;
        if (saved) render();
      }
      group(visible);
    }, { refresh: group.refresh });
  });
}
