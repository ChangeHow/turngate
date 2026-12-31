import { useCallback, useEffect, useState } from 'react';
import type { DetailResult, ModelReport, PageRequest, Sample, Vendor, VendorReport } from '../src/contracts.js';

const compact = new Intl.NumberFormat('en', { notation: 'compact', maximumFractionDigits: 1 });
const metrics = [
  { label: '缓存命中率', short: '缓存命中', unit: '%' },
  { label: 'TPS', short: 'TPS', unit: ' tok/s' },
  { label: 'QPM · 峰值', short: 'QPM 峰值', unit: '' },
  { label: 'TTFT · 中位数', short: 'TTFT', unit: ' ms' },
];
const modelMetrics = [
  { label: 'Token 用量', unit: '' },
  metrics[0]!, metrics[1]!, metrics[3]!,
];
const format = (n: number) => +n.toFixed(1);

function useDetail<T>(load: () => Promise<DetailResult<T>>, active: boolean, revision: number, hours?: number) {
  const [state, setState] = useState<{ report: T | null; failed: boolean; hours: number | undefined }>({
    report: null, failed: false, hours: undefined,
  });
  const [attempt, retry] = useState(0);
  useEffect(() => {
    if (!active) return;
    let current = true;
    void load().then(({ report }) => {
      if (current) setState(previous => ({
        report: report ?? (previous.hours === hours ? previous.report : null),
        failed: !report, hours,
      }));
    }, () => {
      if (current) setState(previous => ({
        report: previous.hours === hours ? previous.report : null, failed: true, hours,
      }));
    });
    return () => { current = false; };
  }, [load, active, revision, hours, attempt]);
  return { report: state.hours === hours ? state.report : null, failed: state.hours === hours && state.failed,
    retry: () => retry(n => n + 1) };
}

export function Indicators({ summary, median, loading = false }: {
  summary: Sample | null; median: number | null; loading?: boolean;
}) {
  const cards = [
    { label: 'Token 用量', unit: ' Token', value: summary?.tokens == null ? null : compact.format(summary.tokens) },
    ...metrics.map((metric, i) => ({ ...metric, value: summary?.metrics[i] })),
    { label: 'QPM · 中位数', unit: '', value: median },
  ];
  return <div className={`bento daily-indicators${loading ? ' skeleton' : ''}`} aria-busy={loading || undefined}>
    {cards.map(({ label, unit, value }) => <article className="quota" key={label}>
      <small>{label}</small>
      <div className="windows"><div className="value">
        {loading ? <span className="placeholder" aria-hidden="true"/> :
          value == null ? '—' : <>{typeof value === 'number' ? format(value) : value}<small>{unit}</small></>}
      </div></div>
    </article>)}
  </div>;
}

function TimeSeries({ buckets, metric, date, color, hasDaily }: {
  buckets: VendorReport['buckets']; metric: number; date: string; color: string; hasDaily: boolean;
}) {
  const [active, setActive] = useState<number>();
  const { label, unit } = metrics[metric]!;
  const width = 100 / buckets.length;
  const values = buckets.map(bucket => bucket.metrics[metric] ?? null);
  const measured = values.filter(value => value !== null);
  const minimum = Math.min(...measured);
  const span = Math.max(...measured) - minimum;
  const x = (i: number) => (i + .5) * width;
  const y = (value: number) => span ? 50 - 40 * (value - minimum) / span : 30;
  // The Host includes the offset at each boundary; the viewer may be in a
  // different zone. Show the local date when the window crosses midnight.
  const clock = (value: string) => `${value.slice(0, 10) === date ? '' : `${value.slice(5, 10)} `}${value.slice(11, 16)}`;
  const gaps: { first: number; end: number }[] = [];
  const path = values.map((value, i) => {
    if (value === null) {
      const gap = gaps.at(-1);
      if (gap?.end === i) gap.end++;
      else gaps.push({ first: i, end: i + 1 });
      return '';
    }
    const previous = values[i - 1];
    if (previous == null) return `M${x(i)},${y(value)}`;
    const middle = (x(i - 1) + x(i)) / 2;
    return `C${middle},${y(previous)} ${middle},${y(value)} ${x(i)},${y(value)}`;
  }).join(' ');
  const hovered = active === undefined ? null : values[active];
  const gap = active === undefined ? undefined : gaps.find(({ first, end }) => active >= first && active < end);
  return <div className="detail-trend" style={{ color }}>
    <div className="trend-plot" tabIndex={0} role="group" aria-label={`${label} · 15 分钟趋势，按左右方向键查看时段`}
      onBlur={() => setActive(undefined)}
      onFocus={() => setActive(index => index ?? buckets.length - 1)}
      onPointerMove={event => {
        const bounds = event.currentTarget.getBoundingClientRect();
        const index = Math.floor((event.clientX - bounds.left) * buckets.length / bounds.width);
        setActive(Math.max(0, Math.min(buckets.length - 1, index)));
      }}
      onPointerLeave={() => setActive(undefined)}
      onKeyDown={event => {
        if (event.key !== 'ArrowLeft' && event.key !== 'ArrowRight') return;
        event.preventDefault();
        const delta = event.key === 'ArrowLeft' ? -1 : 1;
        setActive(index => Math.max(0, Math.min(buckets.length - 1, (index ?? 0) + delta)));
      }}>
      <svg viewBox="0 0 100 58" preserveAspectRatio="none" aria-hidden="true">
        <path d="M0,56 H100" stroke="var(--oc-border)" vectorEffect="non-scaling-stroke"/>
        {gaps.map(({ first, end }) => <rect key={first} className="trend-gap" x={first * width} y="2"
          width={(end - first) * width} height="54"/>)}
        <path d={path} fill="none" stroke="currentColor" strokeWidth="1.6" vectorEffect="non-scaling-stroke"/>
        {values.map((value, i) => value !== null && values[i - 1] == null && values[i + 1] == null &&
          <line key={i} x1={x(i)} x2={x(i)} y1={y(value)} y2={y(value) + .01}
            stroke="currentColor" strokeWidth="3" strokeLinecap="round" vectorEffect="non-scaling-stroke"/>)}
        {active !== undefined && hovered != null && <>
          <line x1={x(active)} x2={x(active)} y1="2" y2="56" stroke="currentColor"
            opacity=".35" vectorEffect="non-scaling-stroke"/>
          <line x1={x(active)} x2={x(active)} y1={y(hovered)} y2={y(hovered) + .01} stroke="currentColor"
            strokeWidth="5" strokeLinecap="round" vectorEffect="non-scaling-stroke"/>
        </>}
      </svg>
      {!measured.length && active === undefined && <small className="trend-empty">
        {hasDaily ? '所选时段没有分时样本，可查看上方日汇总。' : '所选时段没有分时样本。'}
      </small>}
      {active !== undefined && <output className="trend-tooltip"
        style={{ left: `${Math.max(25, Math.min(75, x(active)))}%` }}>
        <small>{clock(buckets[gap?.first ?? active]!.start)}–{clock(buckets[(gap?.end ?? active + 1) - 1]!.end)}</small>
        <strong>{hovered == null ? '缺少数据' : `${format(hovered)}${unit}`}</strong>
      </output>}
    </div>
    <div className="line trend-axis">
      <small>{clock(buckets[0]!.start)}</small>
      {gaps.length > 0 && <small><span className="trend-gap-key"/> 缺少数据</small>}
      <small>{clock(buckets.at(-1)!.end)}</small>
    </div>
  </div>;
}

function Models({ report, loading }: { report: ModelReport | null; loading: boolean }) {
  const rows = loading ? Array.from({ length: 6 }, () => null) : report?.items ?? [];
  return <section className={`model-usage${loading ? ' skeleton' : ''}`} aria-label="模型用量" aria-busy={loading || undefined}>
    {!loading && rows.length === 0 && report && <small>当日暂无已归到模型的用量</small>}
    {rows.length > 0 && <ul className={loading ? 'model-skeleton-page' : undefined} aria-hidden={loading || undefined}>
      {rows.map((row, i) => {
        const values = row ? [compact.format(row.tokens), row.metrics[0], row.metrics[1], row.metrics[3]] : [];
        return <li key={row?.id ?? i}>
          {row ? <strong>{row.name ?? '名称不可用'}</strong> : <span className="placeholder"/>}
          <dl>{modelMetrics.map(({ label, unit }, j) => {
            const value = values[j];
            return <div key={label}><dt>{label}</dt>
              <dd>{loading ? <span className="placeholder"/> :
                value == null ? '—' : `${typeof value === 'number' ? format(value) : value}${unit}`}</dd></div>;
          })}</dl>
        </li>;
      })}
    </ul>}
    {!loading && !!report?.unattributed && <small>另有 {compact.format(report.unattributed)} Token 未能归到模型</small>}
  </section>;
}

function DetailNotice({ hasData, retry }: { hasData: boolean; retry: () => void }) {
  return <div className="notice" role="status">
    <small>{hasData ? '暂未更新 · 显示上次结果' : '数据暂不可用'}</small>
    <button type="button" className="bulk-action" onClick={retry}>重试</button>
  </div>;
}

export function DailyDetails({ request, date, vendor, color, active, revision, hours, setHours }: {
  request: PageRequest; date: string; vendor: Vendor; color: string; active: boolean; revision: number;
  hours: 6 | 24; setHours: (hours: 6 | 24) => void;
}) {
  const [metric, setMetric] = useState(1);
  const fetchVendor = useCallback(() => request('/week/vendor', { date, vendor, hours }), [request, date, vendor, hours]);
  const fetchModels = useCallback(() => request('/week/models', { date, vendor }), [request, date, vendor]);
  const performance = useDetail(fetchVendor, active, revision, hours);
  const models = useDetail(fetchModels, active, revision);
  const vendorReport = performance.report;
  const modelReport = models.report;
  const loading = !vendorReport && !performance.failed;
  return <>
    {(vendorReport?.unsaved || modelReport?.unsaved) && <small role="status">统计尚未写入磁盘</small>}
    {performance.failed && <DetailNotice hasData={!!vendorReport} retry={performance.retry}/>}
    <Indicators summary={vendorReport} median={vendorReport?.medianQPM ?? null} loading={loading}/>
    <section className={`quota timeseries${loading ? ' skeleton' : ''}`} aria-label="15 分钟趋势" aria-busy={loading || undefined}>
      <div className="line trend-controls">
        <div className="tabs trend-options" role="group" aria-label="曲线指标">
          {metrics.map(({ short }, index) => <button type="button" key={short}
            aria-pressed={metric === index} onClick={() => setMetric(index)}>{short}</button>)}
        </div>
        <div className="tabs trend-options" role="group" aria-label="趋势窗口">
          {([6, 24] as const).map(value => <button type="button" key={value}
            aria-pressed={hours === value} onClick={() => setHours(value)}>{value} 小时</button>)}
        </div>
      </div>
      {loading ? <div className="placeholder skeleton-plot" aria-hidden="true"/> :
        vendorReport && <TimeSeries key={`${metric}/${hours}`} buckets={vendorReport.buckets}
          metric={metric} date={date} color={color} hasDaily={vendorReport.metrics[metric] != null}/>}
    </section>
    {models.failed && <DetailNotice hasData={!!modelReport} retry={models.retry}/>}
    {(modelReport || !models.failed) && <Models report={modelReport} loading={!modelReport && !models.failed}/>}
  </>;
}
