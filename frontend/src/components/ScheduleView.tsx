"use client";

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ArrowRight, CalendarClock, CalendarDays, ChevronLeft, ChevronRight, FileText, List, Search } from "lucide-react";
import { Channel, LibraryItem, Post } from "@/lib/types";
import { api } from "@/lib/api";
import { channelLabel } from "@/lib/platforms";
import { postPath, urlParam } from "@/lib/links";
import { dateFromKey, formatDayLong, formatTime, groupPostsByDay, localDateKey, isWaiting, MAX_POST_QUERY_LIMIT, mediaLabels, nextTryText, postDate, postStateLabel, postStatusLabels, rangeBounds, ScheduleRange, selectSchedulePosts, shiftMonth, willDeleteAfterPublish } from "@/lib/schedule";
import { postName } from "@/lib/options";
import { useOrg } from "@/context/OrgContext";
import { PostDetailModal } from "./PostDetailModal";
import { PostStatusBadge } from "./PostStatusBadge";
import { ScheduleBoard } from "./ScheduleBoard";
import { LibrarySchedulerDialog } from "./LibrarySchedulerDialog";
import { LibraryPlan } from "./PostComposer";
import { Select } from "./Select";

const PAGE = 200;
interface ScheduleViewProps { channels: Channel[]; refreshToken: number; onRefresh: () => void; onCompose: () => void; onOpenLibrary: () => void; onEditPost: (post: Post) => void; onEditDraft: (item: LibraryItem, plan?: LibraryPlan) => void }

/** Schedule-first home: loads the visible range from the server (day/week) or pages through everything, with list or week-grid views. */
export function ScheduleView({ channels, refreshToken, onRefresh, onCompose, onOpenLibrary, onEditPost, onEditDraft }: ScheduleViewProps) {
  const { canCreatePost, currentOrg } = useOrg();
  const orgId = currentOrg?.id || "";
  const [range, setRange] = useState<ScheduleRange>("month");
  const [scheduleDay, setScheduleDay] = useState<string | null>(null);
  const [view, setView] = useState<"list" | "grid">("grid");
  const [date, setDate] = useState(() => localDateKey(new Date()));
  const [channel, setChannel] = useState("");
  const [status, setStatus] = useState("");
  const [query, setQuery] = useState("");
  const [selectedId, setSelectedId] = useState<string | null>(() => urlParam("post"));
  // The open post is the page's address, so it can be shared, bookmarked and reloaded.
  useEffect(() => {
    if (!selectedId) return;
    window.history.replaceState({}, "", postPath(selectedId, orgId));
    return () => window.history.replaceState({}, "", window.location.pathname);
  }, [selectedId, orgId]);
  const [posts, setPosts] = useState<Post[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [hasMore, setHasMore] = useState(false);
  const [truncated, setTruncated] = useState(false);
  const [appending, setAppending] = useState(false);
  const epoch = useRef(0);
  const loadedCount = useRef(0);
  const appendingRef = useRef(false);

  /**
   * mode "user": filters/range changed → show the loading state and start from the first page.
   * mode "background": periodic refresh → silent, re-fetches everything already on screen (keeps "load more" pages).
   * mode "append": "Tải thêm" → fetch the next page after what is loaded.
   */
  const load = useCallback(async (mode: "user" | "background" | "append" = "user") => {
    if (mode === "background" && appendingRef.current) return; // never cancel a page the user asked for
    const current = ++epoch.current;
    if (mode === "user") { setLoading(true); loadedCount.current = 0; }
    if (mode === "append") { appendingRef.current = true; setAppending(true); }
    try {
      if (range === "all") {
        const offset = mode === "append" ? loadedCount.current : 0;
        const limit = mode === "background" ? Math.min(Math.max(PAGE, loadedCount.current), MAX_POST_QUERY_LIMIT) : PAGE;
        const page = await api.queryPostsPage({ limit, offset, channel_id: channel || undefined, status: status || undefined });
        if (current !== epoch.current) return;
        // Background refresh at the cap keeps the pages loaded beyond 500 (deduplicated by id); otherwise the
        // server result replaces the list so cancelled/published rows disappear instead of being re-appended.
        const capped = mode === "background" && loadedCount.current > MAX_POST_QUERY_LIMIT && page.posts.length === limit;
        setPosts(prev => {
          if (mode === "append") return [...prev, ...page.posts];
          if (!capped) return page.posts;
          const seen = new Set(page.posts.map(p => p.id));
          return [...page.posts, ...prev.slice(page.posts.length).filter(p => !seen.has(p.id))];
        });
        loadedCount.current = mode === "append" ? loadedCount.current + page.posts.length : capped ? loadedCount.current : page.posts.length;
        setHasMore(page.has_more);
        setTruncated(false);
      } else {
        const { start, end } = rangeBounds(date, range);
        const page = await api.queryPostsPage({ from: start.toISOString(), to: end.toISOString(), limit: MAX_POST_QUERY_LIMIT, channel_id: channel || undefined });
        if (current !== epoch.current) return;
        setPosts(page.posts);
        loadedCount.current = page.posts.length;
        setHasMore(false);
        setTruncated(page.has_more);
      }
      setError(null);
    } catch (err) {
      if (current === epoch.current) setError(err instanceof Error ? err.message : "Không tải được lịch đăng");
    } finally {
      if (current === epoch.current) setLoading(false);
      if (mode === "append") { appendingRef.current = false; setAppending(false); }
    }
  }, [range, date, channel, status]);

  // One effect: a filter/range change is a user load; a refreshToken bump alone is a silent background load.
  const filterKey = `${range}|${date}|${channel}|${status}`;
  const lastFilterKey = useRef("");
  const loadRef = useRef(load);
  loadRef.current = load;
  useEffect(() => {
    if (lastFilterKey.current !== filterKey) { lastFilterKey.current = filterKey; void loadRef.current("user"); return; }
    void loadRef.current("background");
  }, [filterKey, refreshToken]);
  useEffect(() => () => { epoch.current++; }, []);

  const filtered = useMemo(() => {
    const rows = selectSchedulePosts(posts, { date, range: "all", channel, status, query });
    return range === "all" ? rows.reverse() : rows; // "all" lists newest first, matching the server order and the footer note
  }, [posts, date, range, channel, status, query]);
  const groups = useMemo(() => Array.from(groupPostsByDay(filtered).entries()).sort((a, b) => range === "all" ? b[0].localeCompare(a[0]) : a[0].localeCompare(b[0])), [filtered, range]);
  const moveDate = (direction: number) => {
    if (range === "month") { setDate(shiftMonth(date, direction)); return; }
    const next = dateFromKey(date); next.setDate(next.getDate() + direction * (range === "week" ? 7 : 1)); setDate(localDateKey(next));
  };
  const bounds = rangeBounds(date, range);
  const last = new Date(bounds.end); last.setDate(last.getDate() - 1);
  const title = range === "all" ? "Tất cả bài đã tải" : range === "month" ? dateFromKey(date).toLocaleDateString("vi-VN", { month: "long", year: "numeric" }) : range === "day" ? dateFromKey(date).toLocaleDateString("vi-VN", { weekday: "long", day: "numeric", month: "long", year: "numeric" }) : `${bounds.start.toLocaleDateString("vi-VN")} — ${last.toLocaleDateString("vi-VN")}`;
  const showBoard = range !== "all" && view === "grid";
  const refreshAfterSchedule = () => { setScheduleDay(null); onRefresh(); void load("background"); };

  return <section aria-label="Lịch đăng bài">
    <div className="schedule-toolbar">
      <div className="schedule-range" role="group" aria-label="Phạm vi lịch">{([{ id: "day", label: "Ngày" }, { id: "week", label: "Tuần" }, { id: "month", label: "Tháng" }, { id: "all", label: "Tất cả" }] as const).map(item => <button key={item.id} aria-pressed={range === item.id} onClick={() => setRange(item.id)}>{item.label}</button>)}</div>
      {range !== "all" && <div className="schedule-date-controls"><button className="dispatch-icon-button" onClick={() => moveDate(-1)} aria-label={range === "month" ? "Tháng trước" : range === "week" ? "Tuần trước" : "Ngày trước"}><ChevronLeft size={18} /></button><label className="sr-only" htmlFor="schedule-date">Chọn ngày</label><input id="schedule-date" type="date" value={date} onChange={event => { if (event.target.value) setDate(event.target.value); }} /><button className="dispatch-icon-button" onClick={() => moveDate(1)} aria-label={range === "month" ? "Tháng sau" : range === "week" ? "Tuần sau" : "Ngày sau"}><ChevronRight size={18} /></button><button className="schedule-today" onClick={() => setDate(localDateKey(new Date()))}>Hôm nay</button></div>}
      <h2 className="schedule-title" aria-live="polite">{title}</h2>
      {range !== "all" && <div className="schedule-range" role="group" aria-label="Kiểu hiển thị"><button aria-pressed={view === "grid"} onClick={() => setView("grid")} aria-label="Lưới lịch"><CalendarDays size={15} /></button><button aria-pressed={view === "list"} onClick={() => setView("list")} aria-label="Danh sách"><List size={15} /></button></div>}
      
      {canCreatePost && <button className="dispatch-button primary schedule-primary" onClick={() => setScheduleDay(localDateKey(new Date()))}><CalendarClock size={16} aria-hidden="true" />Lên lịch bài trong kho</button>}
    </div>
    <div className="schedule-filters">
      <Select aria-label="Kênh" value={channel} onChange={setChannel}><option value="">Tất cả kênh</option>{channels.map(item => <option key={item.id} value={item.id}>{channelLabel(item, channels)}</option>)}</Select>
      <Select aria-label="Trạng thái" value={status} onChange={setStatus}><option value="">Tất cả trạng thái</option>{Object.entries(postStatusLabels).map(([value, label]) => <option key={value} value={value}>{label}</option>)}</Select>
      <div className="schedule-search"><Search size={15} aria-hidden="true" /><input type="search" aria-label="Tìm bài viết" value={query} onChange={event => setQuery(event.target.value)} placeholder="Tìm nội dung, kênh, lô bài…" /></div>
    </div>
    {error && <div className="dispatch-error" role="alert">{error}<button onClick={() => load("user")}>Thử lại</button></div>}
    {loading && posts.length === 0 ? <div className="schedule-empty" role="status">Đang tải lịch đăng…</div>
      : showBoard ? <ScheduleBoard mode={range as "day" | "week" | "month"} dateKey={date} posts={filtered} channels={channels} channelFilter={channel} refreshToken={refreshToken} onOpenPost={setSelectedId} onEditDraft={onEditDraft} onOpenDay={day => { setDate(day); setRange("day"); }} onChanged={() => { onRefresh(); void load("background"); }} />
      : groups.length === 0 ? <div className="schedule-empty"><FileText size={27} aria-hidden="true" /><h3>Chưa có bài phù hợp.</h3><button className="dispatch-button" onClick={onCompose}>Tạo bài<ArrowRight size={16} /></button></div>
      : groups.map(([key, items]) => <section key={key} className="schedule-day" aria-label={key === "unknown" ? "Chưa có thời gian" : key}>
        <div className="schedule-day-title"><h3>{key === "unknown" ? "Chưa có thời gian" : formatDayLong(dateFromKey(key))}</h3><span>{items.length} bài</span></div>
        <div className="schedule-table-heading" aria-hidden="true"><span>Thời gian</span><span>Nội dung</span><span>Kênh</span><span>Trạng thái</span><span /></div>
        {items.map(post => {
          const at = postDate(post);
          const preview = ["IMAGE", "ALBUM"].includes(post.media_type) ? post.media_urls?.[0] : undefined;
          return <article className="schedule-post" key={post.id}>
            <div className="schedule-post-time"><time dateTime={Number.isNaN(at.getTime()) ? undefined : at.toISOString()}>{Number.isNaN(at.getTime()) ? "—" : formatTime(at)}</time></div>
            <div className="schedule-post-content">{preview ? <img src={preview} alt="" loading="lazy" className="schedule-thumbnail" onError={event => { event.currentTarget.style.display = "none"; }} /> : <span className="schedule-thumbnail placeholder"><FileText size={18} aria-hidden="true" /></span>}<div><button className="schedule-post-title" onClick={() => setSelectedId(post.id)}>{postName(post)}</button><small>{mediaLabels[post.media_type] || post.media_type}{post.media_urls && post.media_urls.length > 1 ? ` · ${post.media_urls.length} tệp` : ""}{post.batch_name ? ` · Lô: ${post.batch_name}` : ""}{willDeleteAfterPublish(post) ? " · sẽ xoá mềm khỏi kho sau khi đăng" : ""}</small>{isWaiting(post) ? <small>{nextTryText(post)}</small> : post.status === "FAILED" && <p className="schedule-failure">{postStateLabel(post)}</p>}</div></div>
            <span className="schedule-channel">{channelLabel({ name: post.channel_name || channels.find(item => item.id === post.channel_id)?.name || "Kênh", platform: post.platform || "FACEBOOK" }, channels)}</span>
            <div className="schedule-post-status"><PostStatusBadge post={post} /></div>
            <button className="dispatch-icon-button schedule-detail" onClick={() => setSelectedId(post.id)} aria-label={`Xem chi tiết bài ${postName(post).slice(0, 40)}`}><ArrowRight size={18} /></button>
          </article>;
        })}
      </section>)}
    {range === "all" && hasMore && <div className="schedule-more"><button className="dispatch-button" onClick={() => load("append")} disabled={loading || appending} aria-busy={appending}>{appending ? "Đang tải…" : "Tải thêm bài cũ hơn"}</button></div>}
    <p className="schedule-result-note">{truncated ? `Có hơn ${MAX_POST_QUERY_LIMIT} bài trong khoảng này; hãy thu hẹp phạm vi hoặc lọc theo kênh.` : ""}</p>
    {scheduleDay && <LibrarySchedulerDialog key={scheduleDay} dateKey={scheduleDay} channels={channels} posts={posts} onClose={() => setScheduleDay(null)} onDone={refreshAfterSchedule} onCompose={(item, plan) => { setScheduleDay(null); onEditDraft(item, plan); }} onOpenLibrary={() => { setScheduleDay(null); onOpenLibrary(); }} />}
    {selectedId && <div className="dispatch-legacy"><PostDetailModal key={selectedId} postId={selectedId} channels={channels} refreshToken={refreshToken} onEdit={post => { setSelectedId(null); onEditPost(post); }} onClose={() => setSelectedId(null)} onRefresh={() => { onRefresh(); void load("background"); }} /></div>}
  </section>;
}
