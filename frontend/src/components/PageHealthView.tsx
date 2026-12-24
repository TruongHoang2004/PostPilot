"use client";

import { useCallback, useEffect, useMemo, useState } from "react";
import { AlertTriangle, ArrowLeft, ExternalLink, Info, RefreshCw, ShieldAlert, ShieldCheck } from "lucide-react";
import { api } from "@/lib/api";
import { Channel, ChannelHealthResponse, HealthDay, HealthLevel, PageHealthReport } from "@/lib/types";
import { formatDate } from "@/lib/utils";
import { useDialog } from "@/context/DialogContext";
import { Select } from "./Select";

interface PageHealthViewProps {
  channelId: string;
  channels: Channel[];
  onSelect: (channelId: string) => void;
  onBack: () => void;
}

const STATUS: Record<PageHealthReport["status"], { label: string; tone: string; Icon: typeof ShieldCheck }> = {
  ok: { label: "Ổn định", tone: "success", Icon: ShieldCheck },
  warn: { label: "Cần chú ý", tone: "warning", Icon: AlertTriangle },
  danger: { label: "Nguy hiểm", tone: "danger", Icon: ShieldAlert },
};
const SIGNAL_ICON: Record<HealthLevel, typeof Info> = { ok: ShieldCheck, info: Info, warn: AlertTriangle, danger: ShieldAlert };
const SIGNAL_LABEL: Record<HealthLevel, string> = { ok: "Ổn", info: "Lưu ý", warn: "Cảnh báo", danger: "Nguy hiểm" };
const MEDIA_LABEL: Record<string, string> = { NONE: "Chữ", LINK: "Link", IMAGE: "Ảnh", ALBUM: "Album", VIDEO: "Video", REEL: "Reel" };
const PER_DAY_WARN = 10; // mirrors domain.HealthPostsPerDayWarn

const number = (n: number) => new Intl.NumberFormat("vi-VN").format(n);
const dayLabel = (date: string) => { const [, m, d] = date.split("-"); return `${d}/${m}`; };

/** One Page's statistics and health: posting rhythm, audience, engagement, removed posts, shared content. */
export function PageHealthView({ channelId, channels, onSelect, onBack }: PageHealthViewProps) {
  const { toast } = useDialog();
  const [data, setData] = useState<ChannelHealthResponse | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);

  const load = useCallback(async () => {
    setLoading(true); setError(null);
    try { setData(await api.getChannelHealth(channelId)); }
    catch (e) { setError(e instanceof Error ? e.message : "Không tải được số liệu của Page."); }
    finally { setLoading(false); }
  }, [channelId]);
  useEffect(() => { setData(null); load(); }, [load]);

  const refresh = async () => {
    setRefreshing(true);
    try {
      const res = await api.refreshChannelHealth(channelId);
      setData(res);
      if (res.skipped) toast("Số liệu vừa được cập nhật dưới 2 phút trước.", "info");
      else if (res.collect?.errors?.some(e => e.includes("pages_read_user_content"))) toast("Chưa đọc được tương tác: Page cần quyền mới. Hãy kết nối lại Facebook trong tab Fanpage và cấp đủ quyền.", "warning");
      else if (res.collect?.errors?.length) toast(`Đã cập nhật, nhưng ${res.collect.errors.length} lượt đọc từ Facebook bị lỗi.`, "warning");
      else toast(`Đã cập nhật số liệu (${res.collect?.posts_checked ?? 0} bài).`, "success");
    } catch (e) { toast(e instanceof Error ? e.message : "Không cập nhật được số liệu.", "danger"); }
    finally { setRefreshing(false); }
  };

  const channel = data?.channel ?? channels.find(c => c.id === channelId);
  const report = data?.report;

  return <div className="health-page">
    <div className="health-toolbar">
      <button className="dispatch-button" onClick={onBack}><ArrowLeft size={15} aria-hidden="true" />Tất cả Page</button>
      <div className="health-switch">
        <label htmlFor="health-page-select" className="sr-only">Chọn Page</label>
        <Select id="health-page-select" value={channelId} onChange={onSelect}>
          {channels.map(c => <option key={c.id} value={c.id}>{c.name}</option>)}
        </Select>
      </div>
      <button className="dispatch-button primary" onClick={refresh} disabled={refreshing || loading}>
        <RefreshCw size={15} className={refreshing ? "animate-spin" : ""} aria-hidden="true" />{refreshing ? "Đang đọc từ Facebook…" : "Cập nhật số liệu"}
      </button>
    </div>

    {error && <div className="dispatch-error" role="alert">{error}<button onClick={load}>Thử lại</button></div>}
    {loading && !report && <p className="dispatch-muted">Đang tải số liệu…</p>}

    {report && channel && <>
      <StatusHeader channel={channel} report={report} />
      {report.signals.length > 0 && <section aria-labelledby="health-signals" className="health-section">
        <h2 id="health-signals" className="health-h2">Cần chú ý</h2>
        <ul className="health-signals">
          {report.signals.map(s => { const Icon = SIGNAL_ICON[s.level]; return <li key={s.code} className={`health-signal ${s.level}`}>
            <Icon size={18} aria-hidden="true" />
            <div><p className="health-signal-title"><span className="sr-only">{SIGNAL_LABEL[s.level]}: </span>{s.title}</p><p className="dispatch-muted">{s.detail}</p></div>
          </li>; })}
        </ul>
      </section>}

      <section aria-label="Chỉ số chính" className="health-tiles">
        <Tile label="Người theo dõi" value={report.followers.length ? number(report.followers[report.followers.length - 1].followers) : "—"}
          note={report.followers_change_7d === undefined ? "Chưa đủ 7 ngày số liệu" : `${report.followers_change_7d >= 0 ? "+" : ""}${number(report.followers_change_7d)} trong 7 ngày`} />
        <Tile label="Bài đăng 7 ngày" value={number(report.published_7d)} note={`TB ${report.avg_per_day_7d.toFixed(1)} bài/ngày · tuần trước ${report.published_prev_7d}`} />
        <Tile label="Nhiều nhất trong 1 ngày" value={number(report.max_per_day)} note={report.max_per_day_date ? `ngày ${dayLabel(report.max_per_day_date)} (gồm bài đã lên lịch)` : "—"} />
        <Tile label="Tương tác TB mỗi bài" value={report.avg_interactions_7d === undefined ? "—" : report.avg_interactions_7d.toFixed(1)}
          note={report.avg_interactions_prev_7d === undefined ? "bài 2–7 ngày tuổi" : `tuần trước ${report.avg_interactions_prev_7d.toFixed(1)}`} />
        <Tile label="Bài bị gỡ / bị chặn" value={`${report.removed_posts} / ${report.spam_blocks}`} note="14 ngày qua" />
      </section>

      <CadenceChart days={report.days} minGap={report.min_gap_minutes} shortGaps={report.short_gaps} />

      <section aria-labelledby="health-posts" className="health-section dispatch-panel health-panel">
        <h2 id="health-posts" className="health-h2">Bài đã đăng (14 ngày)</h2>
        {report.posts.length === 0 ? <p className="dispatch-muted">Chưa có bài nào đăng qua PostPilot trong 14 ngày qua.</p> :
          <div className="health-table-wrap"><table className="health-table">
            <thead><tr><th scope="col">Đăng lúc</th><th scope="col">Bài</th><th scope="col" className="num">Cảm xúc</th><th scope="col" className="num">Bình luận</th><th scope="col" className="num">Chia sẻ</th><th scope="col">Trạng thái</th></tr></thead>
            <tbody>{report.posts.map(p => <tr key={p.post_id}>
              <td className="nowrap">{formatDate(p.published_at)}</td>
              <td><span className="health-media">{MEDIA_LABEL[p.media_type] ?? p.media_type}</span> {p.snippet}</td>
              <td className="num">{p.checked ? number(p.reactions) : "—"}</td>
              <td className="num">{p.checked ? number(p.comments) : "—"}</td>
              <td className="num">{p.checked ? (p.media_type === "VIDEO" ? "—" : number(p.shares)) : "—"}</td>
              <td className="nowrap">{p.missing ? <span className="dispatch-status danger"><span />Không còn trên Facebook</span>
                : p.checked ? <a className="health-link" href={`https://facebook.com/${p.external_post_id}`} target="_blank" rel="noreferrer">Xem bài <ExternalLink size={12} aria-hidden="true" /></a>
                : <span className="dispatch-muted">Chưa đọc số liệu</span>}</td>
            </tr>)}</tbody>
          </table></div>}
        <p className="dispatch-muted health-footnote">Bình luận không tính các bình luận PostPilot tự đăng. Chỉ tính bài đăng qua PostPilot.</p>
      </section>

      {report.shared_content.length > 0 && <section aria-labelledby="health-shared" className="health-section dispatch-panel health-panel">
        <h2 id="health-shared" className="health-h2">Trùng nội dung với Page khác</h2>
        <ul className="health-shared">{report.shared_content.map(s => {
          const own = report.posts.find(p => p.post_id === s.post_id);
          return <li key={`${s.post_id}-${s.other_post_id}`}>
            <span className="nowrap">{dayLabel(s.date)}</span>
            <span>{own ? `“${own.snippet}”` : "Bài đã lên lịch"} trùng {s.reason === "media" ? "ảnh/video" : "nội dung chữ"} với <strong>{s.other_channel_name || "Page khác"}</strong></span>
          </li>;
        })}</ul>
      </section>}

      <p className="dispatch-muted health-footnote">
        Facebook không cho đọc <strong>Trạng thái tài khoản</strong> (vi phạm, hạn chế, gậy) qua API. Hãy mở Page trên Facebook → Bảng điều khiển chuyên nghiệp → Trạng thái tài khoản ít nhất mỗi tuần.
        {" "}Số liệu thu thập lúc {report.last_collected_at ? formatDate(report.last_collected_at) : "—"} · ngày tính theo {report.timezone}.
      </p>
    </>}
  </div>;
}

function StatusHeader({ channel, report }: { channel: Channel; report: PageHealthReport }) {
  const s = STATUS[report.status];
  return <section className="dispatch-panel health-header" aria-label="Tình trạng Page">
    <div>
      <p className="dispatch-eyebrow">Sức khoẻ Page</p>
      <h2 className="health-title">{channel.name}</h2>
      <p className="dispatch-muted">
        {channel.category ? `${channel.category} · ` : ""}ID {channel.external_id}
        {channel.connected_account_name ? ` · Kết nối qua ${channel.connected_account_name}` : ""}
      </p>
    </div>
    <span className={`dispatch-status ${s.tone} health-badge`}><s.Icon size={16} aria-hidden="true" />{s.label}</span>
  </section>;
}

function Tile({ label, value, note }: { label: string; value: string; note: string }) {
  return <div className="dispatch-panel health-tile"><p className="dispatch-muted">{label}</p><p className="health-tile-value">{value}</p><p className="dispatch-muted health-tile-note">{note}</p></div>;
}

/** Posts per day: 14 days back, today and 7 days ahead. Published / planned (hatched) / failed stack. */
function CadenceChart({ days, minGap, shortGaps }: { days: HealthDay[]; minGap?: number; shortGaps: number }) {
  const [hover, setHover] = useState<number | null>(null);
  const scale = useMemo(() => Math.max(PER_DAY_WARN + 2, ...days.map(d => d.published + d.planned + d.failed)), [days]);
  const todayIndex = days.findIndex(d => d.upcoming) - 1;
  const h = (n: number) => `${(n / scale) * 100}%`;
  const active = hover === null ? null : days[hover];

  return <section aria-labelledby="health-cadence" className="health-section dispatch-panel health-panel">
    <div className="health-chart-head">
      <h2 id="health-cadence" className="health-h2">Nhịp đăng mỗi ngày</h2>
      <ul className="health-legend" aria-label="Chú thích">
        <li><span className="swatch published" />Đã đăng</li>
        <li><span className="swatch planned" />Đã lên lịch</li>
        <li><span className="swatch failed" />Lỗi</li>
        <li><span className="swatch limit" />Ngưỡng {PER_DAY_WARN} bài</li>
      </ul>
    </div>
    <div className="health-chart" style={{ gridTemplateColumns: `repeat(${days.length}, minmax(0, 1fr))` }} onMouseLeave={() => setHover(null)}>
      <div className="health-limit" style={{ bottom: `calc(20px + (100% - 20px) * ${PER_DAY_WARN / scale})` }} aria-hidden="true" />
      {days.map((d, i) => <button key={d.date} type="button" className={`health-col ${i === todayIndex ? "today" : ""} ${hover === i ? "active" : ""}`}
        onMouseEnter={() => setHover(i)} onFocus={() => setHover(i)} onBlur={() => setHover(null)}
        aria-label={`${dayLabel(d.date)}: ${d.published} đã đăng, ${d.planned} đã lên lịch, ${d.failed} lỗi`}>
        <span className="health-stack">
          {d.failed > 0 && <span className="seg failed" style={{ height: h(d.failed) }} />}
          {d.planned > 0 && <span className="seg planned" style={{ height: h(d.planned) }} />}
          {d.published > 0 && <span className="seg published" style={{ height: h(d.published) }} />}
        </span>
        <span className="health-x">{i === todayIndex ? "Nay" : dayLabel(d.date).slice(0, 2)}</span>
      </button>)}
      {active && <div className="health-tooltip" role="status" style={{ left: `${((hover! + 0.5) / days.length) * 100}%` }}>
        <strong>{dayLabel(active.date)}{active.upcoming ? " (sắp tới)" : ""}</strong>
        <span>Đã đăng: {active.published}</span><span>Đã lên lịch: {active.planned}</span><span>Lỗi: {active.failed}</span>
      </div>}
    </div>
    <p className="dispatch-muted health-footnote">
      {minGap === undefined ? "Chưa có đủ bài để tính khoảng cách giữa hai bài." : `Hai bài gần nhau nhất cách ${minGap} phút`}
      {shortGaps > 0 ? ` · ${shortGaps} lần dưới 60 phút.` : minGap === undefined ? "" : "."}
    </p>
    <details className="health-table-toggle"><summary>Xem dạng bảng</summary>
      <table className="health-table"><thead><tr><th scope="col">Ngày</th><th scope="col" className="num">Đã đăng</th><th scope="col" className="num">Đã lên lịch</th><th scope="col" className="num">Lỗi</th></tr></thead>
        <tbody>{days.map(d => <tr key={d.date}><td>{dayLabel(d.date)}{d.upcoming ? " (sắp tới)" : ""}</td><td className="num">{d.published}</td><td className="num">{d.planned}</td><td className="num">{d.failed}</td></tr>)}</tbody></table>
    </details>
  </section>;
}
