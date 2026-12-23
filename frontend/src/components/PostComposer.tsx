"use client";

import { useCallback, useEffect, useMemo, useState } from "react";
import { AlertTriangle, BookmarkPlus, Calendar, Clock, Eye, Save, Send, X } from "lucide-react";
import { Channel, LibraryItem, MediaType, Post, PostPatch } from "@/lib/types";
import { api } from "@/lib/api";
import { fromLocalInputValue, postDate, toLocalInputValue, validateMedia } from "@/lib/schedule";
import { loadSchedulePrefs, SchedulePrefs } from "@/lib/preferences";
import { useDialog } from "@/context/DialogContext";
import { useOrg } from "@/context/OrgContext";
import { CommentView, PostCommentList } from "./PostCommentList";
import { TargetPicker, TargetSelection, defaultTarget, reconcileTarget, targetChannelIds, targetIsComplete, targetLabel, targetPayload } from "./TargetPicker";
import { CommentsEditor, CommentDraftInput, fromStoredComments, toCommentPayload } from "./CommentsEditor";
import { PostContentFields } from "./PostContentFields";
import { Modal } from "./Modal";
import { SchedulePicker } from "./SchedulePicker";

/** What the composer edits; without it the composer writes a new post. */
export type ComposerEdit = { kind: "library"; item: LibraryItem } | { kind: "post"; post: Post };
interface PostComposerProps { channels: Channel[]; posts: Post[]; onSuccess: () => void; edit?: ComposerEdit; onClose?: (saved: boolean) => void }

const mediaInputs = (source?: LibraryItem | Post) => !source ? [] : source.media_type === "LINK" ? (source.link_url ? [source.link_url] : []) : source.media_urls || [];

/**
 * The only place posts are written: a new post, a library post, or one already on the calendar (including a
 * rejected one going back to review). Target, content with AI assist, media, comments, schedule and preview.
 */
export function PostComposer({ channels, posts, onSuccess, edit, onClose }: PostComposerProps) {
  const { confirm, alert, toast } = useDialog();
  const { channelGroups, canCreatePost, channelRoles, canManageOrg, currentOrg } = useOrg();
  const orgId = currentOrg?.id || "";
  const libraryItem = edit?.kind === "library" ? edit.item : null;
  const editPost = edit?.kind === "post" ? edit.post : null;
  const source = libraryItem || editPost || undefined;
  const rejected = editPost?.status === "REJECTED";
  const [target, setTarget] = useState<TargetSelection>(() => ({ ...defaultTarget([], channelGroups), channelIds: libraryItem?.channel_id ? [libraryItem.channel_id] : [] }));
  const [title, setTitle] = useState(libraryItem?.title || "");
  const [content, setContent] = useState(source?.content || "");
  const [mediaType, setMediaType] = useState<MediaType>(source?.media_type || "NONE");
  const [urls, setUrls] = useState<string[]>(() => mediaInputs(source));
  const initialAt = editPost ? toLocalInputValue(postDate(editPost)) : "";
  const [scheduledAt, setScheduledAt] = useState(initialAt);
  const [comments, setComments] = useState<CommentDraftInput[]>([]);   // posted under the post, in order, right after it is published
  const maxRetries = 3;
  const [prefs, setPrefs] = useState<SchedulePrefs>(() => loadSchedulePrefs(orgId));
  const [uploading, setUploading] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [previewOpen, setPreviewOpen] = useState(false);
  const [alsoSave, setAlsoSave] = useState(false);   // keep a copy in the library when posting

  useEffect(() => { setPrefs(loadSchedulePrefs(orgId)); }, [orgId]);
  // Listings omit comments: load them when an existing item is opened for editing. Until they are
  // loaded the editor stays hidden and a save leaves the stored comments untouched.
  const [commentsState, setCommentsState] = useState<"loading" | "ready" | "failed">(source ? "loading" : "ready");
  const [storedComments, setStoredComments] = useState("[]");   // what the server has, to send comments only when they changed
  const editKind = edit?.kind, editId = source?.id;
  const loadComments = useCallback(async () => {
    if (!editId) return;
    setCommentsState("loading");
    try {
      const stored = fromStoredComments((editKind === "post" ? (await api.getPostDetail(editId)).post : await api.getLibraryItem(editId)).comments);
      setComments(stored); setStoredComments(JSON.stringify(toCommentPayload(stored))); setCommentsState("ready");
    } catch { setCommentsState("failed"); }
  }, [editKind, editId]);
  useEffect(() => { void loadComments(); }, [loadComments]);
  useEffect(() => { setTarget(prev => reconcileTarget(prev, channels, channelGroups, false)); }, [channels, channelGroups]);

  const channelIds = useMemo(() => editPost ? [editPost.channel_id] : targetChannelIds(target, channels, channelGroups), [editPost, target, channels, channelGroups]);
  const otherPosts = useMemo(() => editPost ? posts.filter(p => p.id !== editPost.id) : posts, [editPost, posts]);   // a post never conflicts with itself
  const selectedGroup = channelGroups.find(g => g.id === target.groupId);
  const approvalChannel = (id: string) => channelGroups.some(g => g.require_approval && g.channels?.some(c => c.id === id));
  const isEditorOnApprovalGroup = !canManageOrg && channelIds.some(id => channelRoles[id] === "EDITOR" && ((!editPost && target.mode === "GROUP" && selectedGroup?.require_approval) || approvalChannel(id)));

  const validate = (): string | null => {
    if (!canCreatePost) return "Vai trò hiện tại chỉ được xem, không tạo bài.";
    if (!editPost && !targetIsComplete(target)) return "Chọn Fanpage hoặc nhóm Fanpage để đăng.";
    if (uploading) return "Tệp đang tải lên, vui lòng đợi.";
    if (commentsState === "loading") return "Đang tải bình luận của bài, vui lòng đợi.";
    return validateMedia(mediaType, urls, content);
  };

  const previewComments: CommentView[] = comments.filter(c => c.content.trim() || c.asset).map((c, i) => ({ key: String(i), content: c.content.trim(), images: c.asset ? [c.asset.url] : [] }));

  const libraryPayload = () => ({ title: title.trim(), channel_id: libraryItem?.channel_id || "", content: content.trim(), media_type: mediaType, link_url: mediaType === "LINK" ? urls[0] : "", media_urls: mediaType !== "LINK" ? urls : [], ...(commentsState === "ready" ? { comments: toCommentPayload(comments) } : {}) });

  const handleSubmit = async (publishNow: boolean, submitForApproval = false) => {
    const problem = validate();
    if (problem) { alert({ title: "Chưa thể gửi", message: problem, variant: "warning" }); return; }
    if (publishNow && !submitForApproval) {
      const ok = await confirm({ title: "Đăng ngay", message: `Bài viết sẽ vào hàng đợi và đăng ngay lên ${channelIds.length} Fanpage. Tiếp tục?`, confirmText: "Đăng ngay", variant: "info" });
      if (!ok) return;
    }
    const when = fromLocalInputValue(scheduledAt);
    setSubmitting(true);
    try {
      await api.createPost({
        ...targetPayload(target), content: content.trim(), media_type: mediaType,
        link_url: mediaType === "LINK" ? urls[0] : "", media_urls: mediaType !== "LINK" ? urls : [],
        comments: toCommentPayload(comments),
        scheduled_at: when ? when.toISOString() : "", publish_now: publishNow,
        submit_for_approval: submitForApproval || isEditorOnApprovalGroup, max_retries: maxRetries,
      });
      let libraryFailed = false;
      if (alsoSave) { try { await api.createLibraryItem(libraryPayload()); } catch { libraryFailed = true; } }
      setContent(""); setTitle(""); setUrls([]); setMediaType("NONE"); setScheduledAt(""); setComments([]);
      onSuccess();
      if (libraryFailed) alert({ title: "Bài đã tạo nhưng chưa lưu vào kho", message: "Bài viết đã được tạo, nhưng không lưu được bản sao vào kho. Bạn có thể thêm lại từ tab Kho.", variant: "warning" });
      toast(submitForApproval || isEditorOnApprovalGroup ? "Đã gửi bài vào hộp phê duyệt." : publishNow ? "Đã đưa bài vào hàng đợi. Theo dõi trạng thái trong Lịch đăng." : "Đã lên lịch đăng bài.", "success");
    } catch (err) {
      alert({ title: "Không tạo được bài", message: err instanceof Error ? err.message : "Không xác định", variant: "danger" });
    } finally { setSubmitting(false); }
  };

  /** Saves the edited library post, then puts a copy of it on the calendar. */
  const scheduleLibraryPost = async (submitForApproval: boolean) => {
    if (!libraryItem) return;
    const at = fromLocalInputValue(scheduledAt);
    const problem = validate() || (!at ? "Chọn ngày và giờ đăng." : at.getTime() < Date.now() ? "Giờ đăng đã qua. Hãy chọn một thời điểm trong tương lai." : null);
    if (problem || !at) { alert({ title: "Chưa thể lên lịch", message: problem || "Chọn ngày và giờ đăng.", variant: "warning" }); return; }
    const review = submitForApproval || isEditorOnApprovalGroup;
    setSubmitting(true);
    let saved = false;
    try {
      await api.updateLibraryItem(libraryItem.id, libraryPayload());
      saved = true;
      const res = await api.scheduleLibraryItem(libraryItem.id, { ...targetPayload(target), scheduled_at: at.toISOString(), submit_for_approval: review, max_retries: maxRetries });
      toast(review ? `Đã gửi ${res.count} bài vào hộp phê duyệt.` : `Đã lên lịch ${res.count} bài.`, "success");
      onClose?.(true);
    } catch (err) {
      alert({ title: saved ? "Đã lưu bài nhưng chưa lên lịch được" : "Không lưu được vào kho", message: err instanceof Error ? err.message : "Không xác định", variant: "danger" });
    } finally { setSubmitting(false); }
  };

  /** Saves a post that already exists. Only what changed is sent: a schedule-only edit must not cost an approval. */
  const savePost = async () => {
    if (!editPost) return;
    const at = fromLocalInputValue(scheduledAt);
    const problem = validate() || (!at ? "Chọn thời gian đăng hợp lệ." : null);
    if (problem || !at) { alert({ title: "Chưa thể lưu", message: problem || "Chọn thời gian đăng hợp lệ.", variant: "warning" }); return; }
    const patch: PostPatch = {};
    if (content.trim() !== editPost.content.trim()) patch.content = content.trim();
    if (mediaType !== editPost.media_type || JSON.stringify(urls) !== JSON.stringify(mediaInputs(editPost))) {
      patch.media_type = mediaType; patch.link_url = mediaType === "LINK" ? urls[0] : ""; patch.media_urls = mediaType !== "LINK" ? urls : [];
    }
    if (commentsState === "ready" && JSON.stringify(toCommentPayload(comments)) !== storedComments) patch.comments = toCommentPayload(comments);
    if (scheduledAt !== initialAt) patch.scheduled_at = at.toISOString();
    if (!rejected && Object.keys(patch).length === 0) { toast("Bài không có gì thay đổi.", "info"); onClose?.(false); return; }
    setSubmitting(true);
    try {
      if (rejected) { await api.submitPostForApproval(editPost.id, patch); toast("Đã gửi bài vào hộp phê duyệt.", "success"); }
      else {
        const updated = await api.updatePost(editPost.id, patch);
        toast(updated.status === "PENDING_APPROVAL" && editPost.status !== "PENDING_APPROVAL" ? "Đã lưu. Bài quay về chờ duyệt vì nội dung thay đổi."
          : editPost.status === "FAILED" ? (patch.scheduled_at ? "Đã đổi lịch; bài sẽ được thử đăng lại vào giờ mới." : "Đã lưu. Bài vẫn ở trạng thái lỗi: đổi giờ hoặc bấm thử lại để đăng.") : "Đã lưu thay đổi.", "success");
      }
      onClose?.(true);
    } catch (err) {
      alert({ title: rejected ? "Không gửi duyệt được" : "Không lưu được", message: err instanceof Error ? err.message : "Không xác định", variant: "danger" });
    } finally { setSubmitting(false); }
  };

  /** Keeps the current content as a library post (not bound to any Fanpage), or updates the one being edited. */
  const saveToLibrary = async () => {
    if (!canCreatePost) { alert({ title: "Chưa thể lưu", message: "Vai trò hiện tại chỉ được xem, không tạo bài.", variant: "warning" }); return; }
    const problem = uploading ? "Tệp đang tải lên, vui lòng đợi." : commentsState === "loading" ? "Đang tải bình luận của bài, vui lòng đợi." : validateMedia(mediaType, urls, content);
    if (problem) { alert({ title: "Chưa thể lưu", message: problem, variant: "warning" }); return; }
    setSubmitting(true);
    try {
      const payload = libraryPayload();
      if (libraryItem) { await api.updateLibraryItem(libraryItem.id, payload); toast("Đã cập nhật bài trong kho.", "success"); onClose?.(true); return; }
      await api.createLibraryItem(payload);
      onSuccess();
      toast("Đã lưu vào Kho nội dung. Bấm vào một ngày trên lịch để lên lịch.", "success");
      setContent(""); setTitle(""); setUrls([]); setMediaType("NONE"); setComments([]);
    } catch (err) {
      alert({ title: "Không lưu được vào kho", message: err instanceof Error ? err.message : "Không xác định", variant: "danger" });
    } finally { setSubmitting(false); }
  };

  const pageName = editPost ? editPost.channel_name || channels.find(c => c.id === editPost.channel_id)?.name || "Fanpage" : "";
  const previewName = editPost ? pageName : libraryItem && !targetIsComplete(target) ? "Bài trong kho" : targetLabel(target, channels, channelGroups);
  const ids = edit ? "edit" : "compose";   // the create page stays mounted (hidden) while something is edited
  const heading = rejected ? "Sửa và gửi duyệt lại" : editPost ? "Sửa bài đã lên lịch" : libraryItem ? "Sửa bài trong kho" : "Soạn bài";
  const when = fromLocalInputValue(scheduledAt);
  const disabled = submitting || uploading || !canCreatePost;
  const hasTarget = targetIsComplete(target);
  const libraryOnly = !editPost && !hasTarget;   // no Fanpage chosen: the draft can only go to the library
  const schedule = (review: boolean) => libraryItem ? scheduleLibraryPost(review) : handleSubmit(false, review);
  const postActions = editPost || libraryOnly ? null : isEditorOnApprovalGroup
    ? <button type="button" className="dispatch-button primary" disabled={disabled} onClick={() => schedule(true)}><Clock size={16} />{submitting ? "Đang gửi…" : "Gửi duyệt"}</button> : <>
    <button type="button" className="dispatch-button" disabled={disabled} onClick={() => schedule(true)}><Clock size={16} />Gửi duyệt</button>
    <button type="button" className={`dispatch-button${libraryItem ? " primary" : ""}`} disabled={disabled} onClick={() => schedule(false)}><Calendar size={16} />{when || libraryItem ? "Lên lịch" : "Lưu lịch (giờ hiện tại)"}</button>
    {!libraryItem && <button type="button" className="dispatch-button primary" disabled={disabled} onClick={() => handleSubmit(true, false)}><Send size={16} />{submitting ? "Đang xử lý…" : "Đăng ngay"}</button>}
  </>;
  return <div>
    <form className="composer-layout" onSubmit={e => e.preventDefault()} aria-label={heading}>
      {!canCreatePost && <p className="dispatch-note warning composer-span">Bạn chỉ có quyền xem. Liên hệ quản trị viên để được cấp quyền tạo bài.</p>}
      {rejected && editPost?.rejection_note && <p className="dispatch-note warning composer-span"><AlertTriangle size={14} aria-hidden="true" />Yêu cầu sửa: {editPost.rejection_note}</p>}
      <section className="dispatch-panel composer-form composer-main" aria-labelledby={`${ids}-write-heading`}>
        <div className="dispatch-section-heading"><h2 id={`${ids}-write-heading`}>{heading}</h2></div>
        {!editPost && <label className="dispatch-field">Tiêu đề (tuỳ chọn, để tìm trong kho)<input value={title} maxLength={255} onChange={e => setTitle(e.target.value)} placeholder="Ví dụ: Khuyến mãi cuối tuần" /></label>}
        <PostContentFields idPrefix={ids} content={content} onContentChange={setContent} mediaType={mediaType} onMediaTypeChange={setMediaType} urls={urls} onUrlsChange={setUrls} onUploadingChange={setUploading} />
        {commentsState === "ready" ? <CommentsEditor value={comments} onChange={setComments} onUploadingChange={setUploading} />
          : commentsState === "loading" ? <p className="dispatch-muted text-sm" role="status">Đang tải bình luận của bài…</p>
          : <p className="dispatch-error" role="alert">Không tải được bình luận. Lưu lúc này sẽ giữ nguyên bình luận cũ.<button type="button" onClick={() => void loadComments()}>Thử lại</button></p>}
        <div className="composer-actions">
          {edit && <button type="button" className="dispatch-button" disabled={submitting} onClick={() => onClose?.(false)}><X size={16} />Huỷ</button>}
          <button type="button" className="dispatch-button" onClick={() => setPreviewOpen(true)}><Eye size={16} />Xem trước</button>
          <button type="button" className="dispatch-button primary" disabled={disabled} onClick={editPost ? savePost : saveToLibrary}>{rejected ? <Send size={16} /> : <Save size={16} />}{submitting ? "Đang lưu…" : rejected ? "Gửi duyệt lại" : editPost ? "Lưu thay đổi" : "Lưu"}</button>
        </div>
      </section>
      <aside className="dispatch-panel composer-form composer-config" aria-labelledby={`${ids}-route-heading`}>
        <div className="dispatch-section-heading"><h2 id={`${ids}-route-heading`}>Cấu hình đăng bài</h2></div>
        {editPost ? <div><span className="composer-label">Đăng lên</span><p className="composer-fixed-page"><span className="dispatch-avatar" aria-hidden="true">{pageName.slice(0, 1).toUpperCase()}</span><strong>{pageName}</strong></p></div>
          : <TargetPicker channels={channels} channelGroups={channelGroups} value={target} onChange={setTarget} idPrefix={ids} />}
        {libraryOnly ? <p className="dispatch-note"><BookmarkPlus size={14} aria-hidden="true" />{libraryItem ? "Chọn Fanpage và giờ đăng nếu muốn lên lịch bài này luôn." : "Chưa chọn Fanpage: bài sẽ được lưu vào Kho nội dung."}</p> : <>
          <div aria-label="Thời gian">
            <SchedulePicker compact allowEmpty={!editPost} label={edit ? "Giờ đăng" : "Giờ đăng (tuỳ chọn)"} id={`${ids}-schedule`} value={scheduledAt} onChange={setScheduledAt} posts={otherPosts} channelIds={channelIds} prefs={prefs} />
          </div>
          {editPost && isEditorOnApprovalGroup && !["DRAFT", "PENDING_APPROVAL", "REJECTED"].includes(editPost.status) && <p className="dispatch-note">Đổi nội dung, tệp hoặc bình luận sẽ đưa bài về chờ duyệt; chỉ đổi giờ thì giữ nguyên.</p>}
          {!edit && <label className="check-item inline"><input type="checkbox" checked={alsoSave} onChange={e => setAlsoSave(e.target.checked)} /><span>Lưu bản sao vào Kho nội dung</span></label>}
        </>}
        {postActions && <div className="composer-actions">{postActions}</div>}
      </aside>
    </form>
    {previewOpen && <Modal labelledBy={`${ids}-preview-heading`} onClose={() => setPreviewOpen(false)}>
      <section className="dispatch-panel composer-preview">
        <div className="dispatch-section-heading"><h2 id={`${ids}-preview-heading`}>Xem trước bài viết</h2><button type="button" className="dispatch-icon-button" onClick={() => setPreviewOpen(false)} aria-label="Đóng"><X size={20} /></button></div>
      <div className="flex items-center gap-3 mt-6"><span className="dispatch-avatar">{previewName.slice(0, 1).toUpperCase()}</span><div className="min-w-0"><h2 className="text-sm font-semibold break-words">{previewName}</h2><p className="dispatch-muted text-xs mt-1">{channelIds.length > 1 ? `${channelIds.length} Fanpage` : "Facebook · Bài viết"}</p></div></div>
      <p className="composer-preview-content">{content || "Nội dung bạn viết sẽ xuất hiện tại đây."}</p>
      {["IMAGE", "ALBUM"].includes(mediaType) && urls.map(url => <img key={url} className="composer-preview-media" src={url} alt="Ảnh đính kèm" />)}
      {["VIDEO", "REEL"].includes(mediaType) && urls[0] && <video className="composer-preview-media" src={urls[0]} controls preload="metadata" />}
      {mediaType === "LINK" && urls[0] && <p className="dispatch-muted text-xs mt-4 break-all">{urls[0]}</p>}
      {previewComments.length > 0 && <section className="detail-comments"><h3>Bình luận tự động ({previewComments.length})</h3><PostCommentList pageName={previewName} comments={previewComments} /></section>}
      <div className="composer-preview-foot"><p className="text-xs dispatch-muted">{when ? `Dự kiến: ${when.toLocaleString("vi-VN")}` : "Chưa chọn thời gian đăng"}</p><p className="text-xs dispatch-muted mt-3">Bản xem trước nội dung. Hiển thị thực tế trên Facebook có thể khác.</p></div>
      </section>
    </Modal>}
  </div>;
}
