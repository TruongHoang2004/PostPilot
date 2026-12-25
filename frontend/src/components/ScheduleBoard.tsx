"use client";

import { CSSProperties, DragEvent, KeyboardEvent, MouseEvent, useCallback, useEffect, useRef, useState } from "react";
import { Clock, Copy, ExternalLink, FileText, Link2, Pencil, Trash2, Undo2 } from "lucide-react";
import { Channel, LibraryItem, MediaType, PlatformOptions, Post } from "@/lib/types";
import { api } from "@/lib/api";
import { boardHours, boardTime, canUnschedule, dateFromKey, formatDateTimeShort, formatTime, fromLocalInputValue, groupPostsByDay, isCancellable, isEditable, localDateKey, mediaLabels, monthGrid, postDate, postStateLabel, postStateLine, postTone, sameMonth, toLocalInputValue, weekDays, weekdayShort } from "@/lib/schedule";
import { channelLabel, platformName } from "@/lib/platforms";
import { platformsOf, postName, readDraft } from "@/lib/options";
import { loadSchedulePrefs } from "@/lib/preferences";
import { useDialog } from "@/context/DialogContext";
import { useOrg } from "@/context/OrgContext";
import { fromStoredComments, toCommentPayload } from "./CommentsEditor";
import { Modal } from "./Modal";
import { LibraryPlan } from "./PostComposer";
import { defaultTarget } from "./TargetPicker";

const MONTH_CARDS = 3;

/** What a card carries when it is copied: enough to create an independent post or draft. */
interface Content { title: string; content: string; media_type: MediaType; media_urls: string[]; link_url: string; platform_options?: PlatformOptions; channelId: string; at: Date | null }
type Ref = { kind: "post" | "draft"; id: string };
interface Cell { day: string; hour: number | null }

const postContent = (p: Post): Content => ({ title: "", content: p.content, media_type: p.media_type, media_urls: p.media_urls || [], link_url: p.link_url || "", platform_options: p.platform_options, channelId: p.channel_id, at: postDate(p) });
const draftContent = (d: LibraryItem): Content => ({ title: d.title, content: d.content, media_type: d.media_type, media_urls: d.media_urls || [], link_url: d.link_url || "", platform_options: d.platform_options, channelId: d.channel_id || "", at: null });
/** Listings omit comments, so a copy reads them from its source; a failed read must not create a copy without them. */
const commentsOf = async (ref: Ref) => toCommentPayload(fromStoredComments((ref.kind === "post" ? (await api.getPostDetail(ref.id)).post : await api.getLibraryItem(ref.id)).comments));

export function Thumbnail({ item }: { item: Content }) {
  const url = item.media_urls[0];
  if (url && (item.media_type === "IMAGE" || item.media_type === "ALBUM")) return <img className="board-thumb" src={url} alt="" loading="lazy" draggable={false} />;
  if (url && (item.media_type === "VIDEO" || item.media_type === "REEL")) return <video className="board-thumb" src={`${url}#t=0.1`} preload="metadata" muted playsInline aria-hidden="true" />;
  if (item.media_type === "LINK") return <span className="board-thumb placeholder"><Link2 size={18} aria-hidden="true" /></span>;
  return <span className="board-thumb placeholder text" aria-hidden="true">{item.content.trim().slice(0, 60) || <FileText size={18} />}</span>;
}

interface ScheduleBoardProps {
  mode: "day" | "week" | "month";
  dateKey: string;
  posts: Post[];
  channels: Channel[];
  channelFilter: string;
  refreshToken: number;
  onOpenPost: (postId: string) => void;
  onEditDraft: (item: LibraryItem, plan?: LibraryPlan) => void;
  onOpenDay: (dateKey: string) => void;
  onChanged: () => void;
}

/**
 * Drafts and scheduled posts as cards that can be dragged, copied, pasted and previewed. A draft leaves the tray
 * while it is on the calendar and comes back when it is unscheduled; a pasted card is always independent.
 */
export function ScheduleBoard({ mode, dateKey, posts, channels, channelFilter, refreshToken, onOpenPost, onEditDraft, onOpenDay, onChanged }: ScheduleBoardProps) {
  const { alert, confirm, toast } = useDialog();
  const { canCreatePost, canManageOrg, channelRoles, channelGroups, currentOrg } = useOrg();
  const [drafts, setDrafts] = useState<LibraryItem[]>([]);
  const [moreDrafts, setMoreDrafts] = useState(false);
  const [draftError, setDraftError] = useState("");
  const [selected, setSelected] = useState<Ref | null>(null);
  /** Where the selected card's action menu floats (fixed to the viewport, so the calendar never shifts). */
  const [menuAt, setMenuAt] = useState<CSSProperties | null>(null);
  const menuRef = useRef<HTMLDivElement>(null);
  const [clipboard, setClipboard] = useState<(Content & { source: Ref }) | null>(null);
  const [hover, setHover] = useState<{ item: Content; meta: string } | null>(null);
  const [choose, setChoose] = useState<((channelId: string) => void) | null>(null);
  /** The scheduled post whose exact time is being changed, with the value typed so far. */
  const [timing, setTiming] = useState<{ post: Post; value: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const dragged = useRef<Ref | null>(null);
  /** The month day whose full list is unfolded over its cell (days with more posts than the cell shows). */
  const [openDay, setOpenDay] = useState<{ day: string; style: CSSProperties } | null>(null);
  const [draggingOut, setDraggingOut] = useState(false);
  const dayTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const dayListRef = useRef<HTMLDivElement>(null);
  const prefs = loadSchedulePrefs(currentOrg?.id || "");
  const visible = posts.filter(p => p.status !== "CANCELLED");

  const loadDrafts = useCallback(async () => {
    try {
      const page = await api.getLibrary({ unscheduled: true, limit: 100, channel_id: channelFilter || undefined });
      setDrafts(page.items); setMoreDrafts(page.has_more); setDraftError("");
    } catch (err) { setDraftError(err instanceof Error ? err.message : "Không tải được bản nháp"); }
  }, [channelFilter]);
  useEffect(() => { void loadDrafts(); }, [loadDrafts, refreshToken]);

  // The menu closes on a click outside it, Escape, scrolling or resizing. Clicks on cards and on
  // "Chuyển đến" are left to their own handlers (toggle / move the selected card).
  useEffect(() => {
    if (!selected) return;
    const close = () => setSelected(null);
    const onDown = (event: globalThis.MouseEvent) => {
      const target = event.target as Element | null;
      if (target && (menuRef.current?.contains(target) || target.closest(".board-card, .board-place"))) return;
      close();
    };
    const onKey = (event: globalThis.KeyboardEvent) => { if (event.key === "Escape") close(); };
    document.addEventListener("mousedown", onDown);
    document.addEventListener("keydown", onKey);
    window.addEventListener("scroll", close, true);
    window.addEventListener("resize", close);
    return () => {
      document.removeEventListener("mousedown", onDown);
      document.removeEventListener("keydown", onKey);
      window.removeEventListener("scroll", close, true);
      window.removeEventListener("resize", close);
    };
  }, [selected]);

  const unfold = (day: string, count: number, element: HTMLElement, delay: number) => {
    if (dayTimer.current) clearTimeout(dayTimer.current);
    if (dragged.current) return;   // while dragging, the cells stay free as drop targets
    dayTimer.current = setTimeout(() => {
      const r = element.getBoundingClientRect();
      const width = Math.min(Math.max(r.width, 270), window.innerWidth - 16);
      const maxHeight = Math.min(420, window.innerHeight - 16);
      const height = Math.min(maxHeight, 44 + count * 50);
      setDraggingOut(false);
      setOpenDay({ day, style: { width, maxHeight, left: Math.max(8, Math.min(r.left, window.innerWidth - width - 8)), top: Math.max(8, Math.min(r.top, window.innerHeight - height - 8)) } });
    }, delay);
  };
  const fold = (delay = 0) => {
    if (dayTimer.current) clearTimeout(dayTimer.current);
    // Removing the card being dragged would cancel the drag: dragend closes the list then.
    dayTimer.current = setTimeout(() => { if (!dragged.current) setOpenDay(null); }, delay);
  };
  useEffect(() => () => { if (dayTimer.current) clearTimeout(dayTimer.current); }, []);
  // The list is fixed to the viewport: it folds on Escape, resizing or scrolling anything but itself.
  useEffect(() => {
    if (!openDay) return;
    const close = () => { if (!dragged.current) setOpenDay(null); };
    const onScroll = (event: Event) => { if (!(event.target instanceof Node && dayListRef.current?.contains(event.target))) close(); };
    const onKey = (event: globalThis.KeyboardEvent) => { if (event.key === "Escape") close(); };
    window.addEventListener("scroll", onScroll, true);
    window.addEventListener("resize", close);
    document.addEventListener("keydown", onKey);
    return () => { window.removeEventListener("scroll", onScroll, true); window.removeEventListener("resize", close); document.removeEventListener("keydown", onKey); };
  }, [openDay]);

  /** action returns false when it has changed nothing and the person knows why. */
  const run = async (done: string, action: () => Promise<unknown>) => {
    if (busy) return;   // one change at a time: a double drop must not schedule twice
    setBusy(true); setSelected(null); setHover(null);
    try { if (await action() !== false) toast(done, "success"); }
    catch (err) { alert({ title: "Chưa thực hiện được", message: err instanceof Error ? err.message : "Không xác định", variant: "danger" }); }
    finally { setBusy(false); void loadDrafts(); onChanged(); }
  };
  const refuse = (message: string) => alert({ title: "Chưa thể thực hiện", message, variant: "warning" });
  const needsApproval = (channelId: string) => !canManageOrg && channelRoles[channelId] === "EDITOR" && channelGroups.some(g => g.require_approval && g.channels?.some(c => c.id === channelId));
  const withChannel = (preferred: string, action: (channelId: string) => void) => {
    const channelId = preferred || channelFilter || (channels.length === 1 ? channels[0].id : "");
    if (channelId) action(channelId);
    else if (channels.length === 0) refuse("Hãy kết nối một kênh trước.");
    else setChoose(() => action);
  };
  const timeFor = (cell: Cell, source: Date | null, channelId: string) => {
    const at = boardTime(cell.day, cell.hour, source, prefs.timeSlots, new Date(), visible, channelId ? [channelId] : []);
    if (!at) refuse("Không thể lên lịch vào thời điểm đã qua.");
    return at;
  };

  /** A draft as it is now, null if its platform has no rules of its own. false: something is missing, and the composer takes the draft from here. */
  const ready = async (id: string, channelId: string, at: Date, deleteAfter: boolean): Promise<LibraryItem | null | false> => {
    const now = await readDraft(platformsOf([channelId], channels), id, item => api.getLibraryItem(item));
    if (!now || now.missing.length === 0) return now && now.draft;
    if (await confirm({ title: "Chưa thể lên lịch", message: now.missing.join("\n"), confirmText: "Sửa bài", cancelText: "Huỷ", variant: "warning" })) {
      onEditDraft(now.draft, { target: { ...defaultTarget(channels, channelGroups), channelIds: [channelId] }, at: toLocalInputValue(at), deleteAfter });
    }
    return false;
  };

  const reschedule = (post: Post, at: Date) => {
    if (at.getTime() !== postDate(post).getTime()) void run(`Đã chuyển sang ${formatDateTimeShort(at)}.`, () => api.updatePost(post.id, { scheduled_at: at.toISOString() }));
  };
  const saveTime = () => {
    const at = timing && fromLocalInputValue(timing.value);
    if (!timing || !at) return;
    if (at.getTime() <= Date.now()) { refuse("Không thể lên lịch vào thời điểm đã qua."); return; }
    setTiming(null);
    reschedule(timing.post, at);
  };

  const move = (ref: Ref, cell: Cell) => {
    if (ref.kind === "draft") {
      const draft = drafts.find(d => d.id === ref.id);
      if (!draft) return;
      withChannel(draft.channel_id || "", channelId => {
        const at = timeFor(cell, null, channelId);
        if (at) void run(`Đã lên lịch ${formatDateTimeShort(at)}.`, async () => await ready(draft.id, channelId, at, true) !== false
          && api.scheduleLibraryItem(draft.id, { channel_id: channelId, scheduled_at: at.toISOString(), delete_after_publish: true, submit_for_approval: needsApproval(channelId) }));
      });
      return;
    }
    const post = visible.find(p => p.id === ref.id);
    if (!post) return;
    if (!isEditable(post)) { refuse(`Bài “${postStateLabel(post)}” không di chuyển được. Hãy sao chép nếu muốn đăng lại.`); return; }
    const at = timeFor(cell, postDate(post), post.channel_id);
    if (at) reschedule(post, at);
  };

  const paste = (cell: Cell) => {
    const source = clipboard;
    if (!source) return;
    withChannel(source.channelId, channelId => {
      const at = timeFor(cell, source.at, channelId);
      if (at) void run(`Đã dán một bản sao vào ${formatDateTimeShort(at)}.`, async () => {
        const draft = source.source.kind === "draft" ? await ready(source.source.id, channelId, at, false) : null;
        if (draft === false) return false;
        const item = draft ? draftContent(draft) : source;   // the draft may have been finished since it was copied
        return api.createPost({ channel_id: channelId, content: item.content, media_type: item.media_type, media_urls: item.media_urls, link_url: item.link_url, platform_options: item.platform_options, comments: await commentsOf(source.source), scheduled_at: at.toISOString(), submit_for_approval: needsApproval(channelId) });
      });
    });
  };
  const pasteDraft = () => {
    const source = clipboard;
    if (source) void run("Đã tạo một bản nháp mới.", async () => api.createLibraryItem({ channel_id: source.channelId, title: source.title, content: source.content, media_type: source.media_type, media_urls: source.media_urls, link_url: source.link_url, platform_options: source.platform_options, comments: await commentsOf(source.source) }));
  };
  const unschedule = (ref: Ref) => {
    const post = ref.kind === "post" ? visible.find(p => p.id === ref.id) : undefined;
    if (!post) return;
    if (!canUnschedule(post)) { refuse(`Bài “${postStateLabel(post)}” không thể gỡ khỏi lịch.`); return; }
    void run("Đã đưa bài về bản nháp.", () => api.unschedulePost(post.id));
  };
  const contentOf = (ref: Ref) => {
    if (ref.kind === "draft") { const d = drafts.find(x => x.id === ref.id); return d ? draftContent(d) : null; }
    const p = visible.find(x => x.id === ref.id); return p ? postContent(p) : null;
  };
  const copy = (ref: Ref) => {
    const item = contentOf(ref);
    if (item) { setClipboard({ ...item, source: ref }); setSelected(null); toast("Đã sao chép.", "success"); }
  };
  const remove = async (ref: Ref) => {
    const item = contentOf(ref);
    const post = ref.kind === "post" ? visible.find(p => p.id === ref.id) : undefined;
    if (!item) return;
    if (post && !isCancellable(post)) { refuse(`Bài “${postStateLabel(post)}” không xoá được từ lịch.`); return; }
    if (!await confirm({ title: "Xoá bài", message: `Xoá “${postName(item).slice(0, 60)}”? ${post?.publication_unconfirmed ? `Bài có thể đã lên ${platformName(post.platform)}, xoá ở đây không gỡ bài đó.` : "Các bản sao khác không bị ảnh hưởng."}`, confirmText: "Xoá", variant: "danger" })) return;
    void run("Đã xoá.", async () => {
      if (!post) return api.deleteLibraryItem(ref.id);
      await api.cancelPost(post.id);
      // A draft that was moved onto the calendar is the same card, so it must not reappear in the tray.
      if (post.library_item_id && post.delete_after_publish) {
        const free = await api.getLibrary({ unscheduled: true, limit: 100, channel_id: channelFilter || undefined });
        if (free.items.some(d => d.id === post.library_item_id)) await api.deleteLibraryItem(post.library_item_id);
      }
    });
  };

  const allow = (event: DragEvent) => { if (dragged.current) event.preventDefault(); };
  const drop = (action: (ref: Ref) => void) => (event: DragEvent) => {
    event.preventDefault();
    const ref = dragged.current; dragged.current = null;
    if (ref && canCreatePost) action(ref);
  };

  const card = (ref: Ref, item: Content, meta: string, tone: string, movable: boolean, size: "small" | "tall" | "wide", cell?: Cell) => {
    const active = selected?.kind === ref.kind && selected.id === ref.id;
    return <button key={ref.id} type="button" className={`board-card ${size} ${tone}`} aria-pressed={active} draggable={canCreatePost && movable}
      aria-label={`${postName(item).slice(0, 60)}, ${meta}`}
      onDragStart={event => { dragged.current = ref; event.dataTransfer.setData("text/plain", ref.id); setHover(null); }}
      onDragEnd={() => { dragged.current = null; }}
      onClick={(event: MouseEvent<HTMLButtonElement>) => {
        if (!canCreatePost) { if (ref.kind === "post") onOpenPost(ref.id); return; }
        setClipboard(null);
        if (active) { setSelected(null); return; }
        const r = event.currentTarget.getBoundingClientRect();
        const width = 220;
        const left = Math.max(8, Math.min(r.left, window.innerWidth - width - 8));
        // Open below the card, or above it when the card is near the bottom of the window.
        setMenuAt(window.innerHeight - r.bottom < 280 ? { left, bottom: window.innerHeight - r.top + 6, width } : { left, top: r.bottom + 6, width });
        setSelected(ref);
      }}
      onDoubleClick={() => { if (ref.kind === "post") onOpenPost(ref.id); }}
      onMouseEnter={() => setHover({ item, meta })} onMouseLeave={() => setHover(null)}
      onFocus={() => setHover({ item, meta })} onBlur={() => setHover(null)}
      onKeyDown={(event: KeyboardEvent) => {
        if (!canCreatePost) return;
        const key = event.key.toLowerCase();
        if ((event.metaKey || event.ctrlKey) && key === "c") { event.preventDefault(); copy(ref); }
        else if ((event.metaKey || event.ctrlKey) && key === "v") { event.preventDefault(); if (cell) paste(cell); else pasteDraft(); }
        else if (key === "delete" || key === "backspace") { event.preventDefault(); void remove(ref); }
      }}>
      <Thumbnail item={item} />
      <span className="board-card-text"><strong>{size === "small" ? meta : postName(item)}</strong><small>{size === "small" ? postName(item) : meta}</small></span>
    </button>;
  };
  const postCard = (post: Post, size: "small" | "tall" | "wide", cell: Cell) => {
    const at = postDate(post);
    const state = postStateLine(post);
    const page = channelLabel({ name: post.channel_name || channels.find(c => c.id === post.channel_id)?.name || "Kênh", platform: post.platform || "FACEBOOK" }, channels);
    return card({ kind: "post", id: post.id }, postContent(post), `${formatTime(at)} · ${state}${size === "wide" ? ` · ${page}` : ""}`, postTone(post), isEditable(post) || canUnschedule(post), size, cell);
  };

  const now = new Date();
  const today = localDateKey(now);
  const selectedPost = selected?.kind === "post" ? visible.find(p => p.id === selected.id) : undefined;
  const placing = canCreatePost && !busy && (clipboard !== null || (selected !== null && (selected.kind === "draft" || (!!selectedPost && isEditable(selectedPost)))));
  const placeButton = (cell: Cell) => {
    if (!placing) return null;
    // Only offer cells the card can really go to: the same time rule as the drop itself.
    const source = clipboard ? clipboard.at : selectedPost ? postDate(selectedPost) : null;
    if (!boardTime(cell.day, cell.hour, source, prefs.timeSlots, now, visible, [])) return null;
    return <button type="button" className="board-place" onClick={() => { if (clipboard) paste(cell); else if (selected) move(selected, cell); }}>{clipboard ? "Dán" : "Chuyển đến"}</button>;
  };
  const byDay = groupPostsByDay(visible, true);
  const inCell = (day: string, hour: number | null) => (byDay.get(day) || []).filter(p => hour === null || postDate(p).getHours() === hour);
  const dayLabel = (day: string) => dateFromKey(day).toLocaleDateString("vi-VN", { weekday: "long", day: "2-digit", month: "2-digit" });
  const columns = mode === "week" ? weekDays(dateKey) : [dateKey];
  const hours = boardHours(columns.flatMap(day => byDay.get(day) || []), prefs.timeSlots);

  return <div className="board">
    <div className="board-main">

      {mode === "month" ? <div className="board-scroll"><div className="board-month">
        {[1, 2, 3, 4, 5, 6, 0].map(i => <span key={i} className="board-head">{weekdayShort[i]}</span>)}
        {monthGrid(dateKey).map(day => {
          const items = inCell(day, null);
          return <div key={day} role="group" aria-label={`${dayLabel(day)}, ${items.length} bài`} className={`board-cell${sameMonth(day, dateKey) ? "" : " outside"}${day === today ? " today" : ""}`}
            onDragOver={allow} onDrop={drop(ref => move(ref, { day, hour: null }))}
            onMouseEnter={items.length > MONTH_CARDS ? event => unfold(day, items.length, event.currentTarget, 180) : undefined}
            onMouseLeave={items.length > MONTH_CARDS ? () => fold(150) : undefined}
            onBlur={event => { if (openDay?.day === day && event.relatedTarget && !event.currentTarget.contains(event.relatedTarget)) fold(); }}>
            <button type="button" className="board-daynum" onClick={() => onOpenDay(day)} aria-label={`Xem ${dayLabel(day)}`}>{dateFromKey(day).getDate()}</button>
            {items.slice(0, MONTH_CARDS).map(post => postCard(post, "small", { day, hour: null }))}
            {items.length > MONTH_CARDS && <button type="button" className="board-more" aria-expanded={openDay?.day === day} onClick={() => onOpenDay(day)}
              onFocus={event => { const cell = event.currentTarget.parentElement; if (cell) unfold(day, items.length, cell, 0); }}>+{items.length - MONTH_CARDS} bài khác</button>}
            {placeButton({ day, hour: null })}
            {openDay?.day === day && items.length > MONTH_CARDS && <div ref={dayListRef} role="group" aria-label={`Tất cả bài ${dayLabel(day)}`} className={`board-day-list${draggingOut ? " dragging" : ""}`} style={openDay.style}
              onDragStart={() => { setTimeout(() => setDraggingOut(true), 0); /* hidden, not removed: removing the source cancels the drag */ }} onDragEnd={() => setOpenDay(null)}>
              <button type="button" className="board-day-head" onClick={() => onOpenDay(day)}><strong>{dayLabel(day)}</strong><span>{items.length} bài</span></button>
              <div className="board-day-cards">{items.map(post => postCard(post, "small", { day, hour: null }))}</div>
              {placeButton({ day, hour: null })}
            </div>}
          </div>;
        })}
      </div></div> : <div className="board-scroll"><div className={`board-times ${mode}`}>
        {mode === "week" && <><span className="board-head" />{columns.map(day => <button key={day} type="button" className={`board-head${day === today ? " today" : ""}`} onClick={() => onOpenDay(day)}>{weekdayShort[dateFromKey(day).getDay()]} {dateFromKey(day).getDate()}</button>)}</>}
        {hours.flatMap(hour => [
          <span key={`h${hour}`} className="board-hour">{String(hour).padStart(2, "0")}:00</span>,
          ...columns.map(day => <div key={`${day}-${hour}`} role="group" aria-label={`${dayLabel(day)}, ${hour} giờ`} className="board-cell" onDragOver={allow} onDrop={drop(ref => move(ref, { day, hour }))}>
            {inCell(day, hour).map(post => postCard(post, mode === "day" ? "wide" : "tall", { day, hour }))}
            {placeButton({ day, hour })}
          </div>),
        ])}
      </div></div>}
    </div>

    {canCreatePost && <aside className="board-tray" aria-label="Bản nháp" onDragOver={allow} onDrop={drop(unschedule)}>
      <h3>Bản nháp · {drafts.length}{moreDrafts ? "+" : ""}</h3>
      {draftError && <p role="alert" className="dispatch-note warning">{draftError}</p>}
      <div className="board-tray-list">{drafts.map(d => card({ kind: "draft", id: d.id }, draftContent(d), mediaLabels[d.media_type] || d.media_type, "neutral", true, "tall"))}</div>
      {clipboard && <button type="button" className="board-place" disabled={busy} onClick={pasteDraft}>Dán thành bản nháp mới</button>}
    </aside>}

    {selected && menuAt && <div ref={menuRef} className="board-menu" role="menu" style={menuAt} aria-label="Thao tác với bài">
      {selectedPost && <button type="button" role="menuitem" onClick={() => { setSelected(null); onOpenPost(selectedPost.id); }}><ExternalLink size={14} aria-hidden="true" />Chi tiết</button>}
      {selectedPost && isEditable(selectedPost) && <button type="button" role="menuitem" onClick={() => { setSelected(null); setTiming({ post: selectedPost, value: toLocalInputValue(postDate(selectedPost)) }); }}><Clock size={14} aria-hidden="true" />Sửa giờ</button>}
      {selected.kind === "draft" && <button type="button" role="menuitem" onClick={() => { const draft = drafts.find(d => d.id === selected.id); setSelected(null); if (draft) onEditDraft(draft); }}><Pencil size={14} aria-hidden="true" />Sửa</button>}
      <button type="button" role="menuitem" onClick={() => copy(selected)}><Copy size={14} aria-hidden="true" />Sao chép</button>
      {selectedPost && canUnschedule(selectedPost) && <button type="button" role="menuitem" onClick={() => unschedule(selected)}><Undo2 size={14} aria-hidden="true" />Gỡ lịch</button>}
      {(!selectedPost || isCancellable(selectedPost)) && <button type="button" role="menuitem" className="danger" onClick={() => void remove(selected)}><Trash2 size={14} aria-hidden="true" />Xoá</button>}
    </div>}
    {clipboard && !selected && <div className="board-clipboard" role="status">
      <span>Đang sao chép “{postName(clipboard).slice(0, 40)}”</span>
      <button type="button" className="dispatch-button" onClick={() => setClipboard(null)}>Bỏ sao chép</button>
    </div>}
    {hover && mode !== "day" && !selected && <div className="board-preview" aria-hidden="true">
      <Thumbnail item={hover.item} />
      <p><strong>{postName(hover.item).slice(0, 120)}</strong><small>{hover.meta}</small></p>
    </div>}
    {timing && <Modal labelledBy="board-time-heading" onClose={() => setTiming(null)}><form className="dispatch-panel board-time" onSubmit={event => { event.preventDefault(); saveTime(); }}>
      <h2 id="board-time-heading">Sửa giờ đăng</h2>
      <p>{postName(postContent(timing.post)).slice(0, 80)}</p>
      <label className="dispatch-field">Giờ đăng<input type="datetime-local" required autoFocus value={timing.value} onChange={event => setTiming({ ...timing, value: event.target.value })} /></label>
      <div><button type="button" className="dispatch-button" onClick={() => setTiming(null)}>Huỷ</button><button type="submit" className="dispatch-button primary" disabled={busy}>Lưu giờ</button></div>
    </form></Modal>}
    {choose && <Modal labelledBy="board-channel-heading" onClose={() => setChoose(null)}><section className="dispatch-panel dispatch-create-org">
      <h2 id="board-channel-heading">Đăng lên kênh nào?</h2>
      <div className="board-choose">{channels.map(c => <button key={c.id} type="button" className="dispatch-button" onClick={() => { const next = choose; setChoose(null); next(c.id); }}>{channelLabel(c, channels)}</button>)}</div>
    </section></Modal>}
  </div>;
}
