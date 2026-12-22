"use client";

import { useEffect, useMemo, useState } from "react";
import { BookmarkPlus, Calendar, Clock, Eye, Save, Send, X } from "lucide-react";
import { Channel, LibraryItem, MediaType, Post } from "@/lib/types";
import { api } from "@/lib/api";
import { fromLocalInputValue, validateMedia } from "@/lib/schedule";
import { loadSchedulePrefs, SchedulePrefs } from "@/lib/preferences";
import { useDialog } from "@/context/DialogContext";
import { useOrg } from "@/context/OrgContext";
import { TargetPicker, TargetSelection, defaultTarget, reconcileTarget, targetChannelIds, targetIsComplete, targetLabel, targetPayload } from "./TargetPicker";
import { CommentsEditor, CommentDraftInput, toCommentPayload } from "./CommentsEditor";
import { PostContentFields } from "./PostContentFields";
import { Modal } from "./Modal";
import { SchedulePicker } from "./SchedulePicker";

/** Library mode: the same composer writes (or edits) a reusable library post instead of a scheduled one. */
export interface LibraryDraft { item: LibraryItem | null }
interface PostComposerProps { channels: Channel[]; posts: Post[]; onSuccess: () => void; libraryDraft?: LibraryDraft; onLibraryClose?: (saved: LibraryItem | null) => void }

/** Single-post composer: target, content with AI assist, media, schedule picker and live preview. */
export function PostComposer({ channels, posts, onSuccess, libraryDraft, onLibraryClose }: PostComposerProps) {
  const { confirm, alert, toast } = useDialog();
  const { channelGroups, canCreatePost, channelRoles, canManageOrg, currentOrg } = useOrg();
  const orgId = currentOrg?.id || "";
  const [target, setTarget] = useState<TargetSelection>(() => defaultTarget([], channelGroups));
  const libraryItem = libraryDraft?.item || null;
  const [title, setTitle] = useState(libraryItem?.title || "");
  const [content, setContent] = useState(libraryItem?.content || "");
  const [mediaType, setMediaType] = useState<MediaType>(libraryItem?.media_type || "NONE");
  const [urls, setUrls] = useState<string[]>(libraryItem ? (libraryItem.media_type === "LINK" ? (libraryItem.link_url ? [libraryItem.link_url] : []) : libraryItem.media_urls || []) : []);
  const [scheduledAt, setScheduledAt] = useState("");
  const [comments, setComments] = useState<CommentDraftInput[]>([]);   // posted under the post, in order, right after it is published
  const maxRetries = 3;
  const [prefs, setPrefs] = useState<SchedulePrefs>(() => loadSchedulePrefs(orgId));
  const [uploading, setUploading] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [previewOpen, setPreviewOpen] = useState(false);
  const [alsoSave, setAlsoSave] = useState(false);   // keep a copy in the library when posting

  useEffect(() => { setPrefs(loadSchedulePrefs(orgId)); }, [orgId]);
  useEffect(() => { setTarget(prev => reconcileTarget(prev, channels, channelGroups, false)); }, [channels, channelGroups]);

  const channelIds = useMemo(() => targetChannelIds(target, channels, channelGroups), [target, channels, channelGroups]);
  const selectedGroup = channelGroups.find(g => g.id === target.groupId);
  const approvalChannel = (id: string) => channelGroups.some(g => g.require_approval && g.channels?.some(c => c.id === id));
  const isEditorOnApprovalGroup = !canManageOrg && channelIds.some(id => channelRoles[id] === "EDITOR" && ((target.mode === "GROUP" && selectedGroup?.require_approval) || approvalChannel(id)));

  const validate = (): string | null => {
    if (!canCreatePost) return "Vai trò hiện tại chỉ được xem, không tạo bài.";
    if (!targetIsComplete(target)) return "Chọn Fanpage hoặc nhóm Fanpage để đăng.";
    if (uploading) return "Tệp đang tải lên, vui lòng đợi.";
    return validateMedia(mediaType, urls, content);
  };

  const libraryPayload = () => ({ title: title.trim(), channel_id: libraryItem?.channel_id || "", content: content.trim(), media_type: mediaType, link_url: mediaType === "LINK" ? urls[0] : "", media_urls: mediaType !== "LINK" ? urls : [] });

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

  /** Keeps the current content as a reusable library post (not bound to any Fanpage); in library mode it creates or updates the edited item. */
  const saveToLibrary = async () => {
    if (!canCreatePost) { alert({ title: "Chưa thể lưu", message: "Vai trò hiện tại chỉ được xem, không tạo bài.", variant: "warning" }); return; }
    const problem = uploading ? "Tệp đang tải lên, vui lòng đợi." : validateMedia(mediaType, urls, content);
    if (problem) { alert({ title: "Chưa thể lưu", message: problem, variant: "warning" }); return; }
    setSubmitting(true);
    try {
      const payload = libraryPayload();
      const saved = libraryItem ? await api.updateLibraryItem(libraryItem.id, payload) : await api.createLibraryItem(payload);
      if (libraryDraft) { toast(libraryItem ? "Đã cập nhật bài trong kho." : "Đã lưu vào Kho nội dung.", "success"); onLibraryClose?.(saved); return; }
      toast("Đã lưu vào Kho nội dung. Bấm vào một ngày trên lịch để lên lịch.", "success");
      setContent(""); setTitle(""); setUrls([]); setMediaType("NONE");
    } catch (err) {
      alert({ title: "Không lưu được vào kho", message: err instanceof Error ? err.message : "Không xác định", variant: "danger" });
    } finally { setSubmitting(false); }
  };

  const previewName = libraryDraft ? "Bài trong kho" : targetLabel(target, channels, channelGroups);
  const when = fromLocalInputValue(scheduledAt);
  const disabled = submitting || uploading || !canCreatePost;
  const hasTarget = targetIsComplete(target);
  const libraryOnly = !libraryDraft && !hasTarget;   // no Fanpage chosen: the draft can only go to the library
  const postActions = libraryDraft || libraryOnly ? null : isEditorOnApprovalGroup
    ? <button type="button" className="dispatch-button primary" disabled={disabled} onClick={() => handleSubmit(false, true)}><Clock size={16} />{submitting ? "Đang gửi…" : "Gửi duyệt"}</button> : <>
    <button type="button" className="dispatch-button" disabled={disabled} onClick={() => handleSubmit(false, true)}><Clock size={16} />Gửi duyệt</button>
    <button type="button" className="dispatch-button" disabled={disabled} onClick={() => handleSubmit(false, false)}><Calendar size={16} />{when ? "Lên lịch" : "Lưu lịch (giờ hiện tại)"}</button>
    <button type="button" className="dispatch-button primary" disabled={disabled} onClick={() => handleSubmit(true, false)}><Send size={16} />{submitting ? "Đang xử lý…" : "Đăng ngay"}</button>
  </>;
  return <div>
    <form className={libraryDraft ? "composer-layout single" : "composer-layout"} onSubmit={e => e.preventDefault()} aria-label={libraryDraft ? (libraryItem ? "Sửa bài trong kho" : "Thêm bài vào kho") : "Soạn một bài viết"}>
      {!canCreatePost && <p className="dispatch-note warning composer-span">Bạn chỉ có quyền xem. Liên hệ quản trị viên để được cấp quyền tạo bài.</p>}
      <section className="dispatch-panel composer-form composer-main" aria-labelledby="compose-write-heading">
        <div className="dispatch-section-heading"><h2 id="compose-write-heading">{libraryDraft ? (libraryItem ? "Sửa bài trong kho" : "Thêm vào kho") : "Soạn bài"}</h2></div>
        <label className="dispatch-field">Tiêu đề (tuỳ chọn, để tìm trong kho)<input value={title} maxLength={255} onChange={e => setTitle(e.target.value)} placeholder="Ví dụ: Khuyến mãi cuối tuần" /></label>
        <PostContentFields idPrefix="compose" content={content} onContentChange={setContent} mediaType={mediaType} onMediaTypeChange={setMediaType} urls={urls} onUrlsChange={setUrls} onUploadingChange={setUploading} />
        {!libraryDraft && <CommentsEditor value={comments} onChange={setComments} onUploadingChange={setUploading} />}
        <div className="composer-actions">
          {libraryDraft && <button type="button" className="dispatch-button" disabled={submitting} onClick={() => onLibraryClose?.(null)}><X size={16} />Huỷ</button>}
          <button type="button" className="dispatch-button" onClick={() => setPreviewOpen(true)}><Eye size={16} />Xem trước</button>
          <button type="button" className="dispatch-button primary" disabled={disabled} onClick={saveToLibrary}><Save size={16} />{submitting ? "Đang lưu…" : "Lưu"}</button>
        </div>
      </section>
      {!libraryDraft && <aside className="dispatch-panel composer-form composer-config" aria-labelledby="compose-route-heading">
        <div className="dispatch-section-heading"><h2 id="compose-route-heading">Cấu hình đăng bài</h2></div>
        <TargetPicker channels={channels} channelGroups={channelGroups} value={target} onChange={setTarget} idPrefix="compose" />
        {libraryOnly ? <p className="dispatch-note"><BookmarkPlus size={14} aria-hidden="true" />Chưa chọn Fanpage: bài sẽ được lưu vào Kho nội dung.</p> : <>
          <div aria-label="Thời gian">
            <SchedulePicker compact label="Giờ đăng (tuỳ chọn)" id="compose-schedule" value={scheduledAt} onChange={setScheduledAt} posts={posts} channelIds={channelIds} prefs={prefs} />
          </div>
          <label className="check-item inline"><input type="checkbox" checked={alsoSave} onChange={e => setAlsoSave(e.target.checked)} /><span>Lưu bản sao vào Kho nội dung</span></label>
        </>}
        {postActions && <div className="composer-actions">{postActions}</div>}
      </aside>}
    </form>
    {previewOpen && <Modal labelledBy="compose-preview-heading" onClose={() => setPreviewOpen(false)}>
      <section className="dispatch-panel composer-preview">
        <div className="dispatch-section-heading"><h2 id="compose-preview-heading">Xem trước bài viết</h2><button type="button" className="dispatch-icon-button" onClick={() => setPreviewOpen(false)} aria-label="Đóng"><X size={20} /></button></div>
      <div className="flex items-center gap-3 mt-6"><span className="dispatch-avatar">{previewName.slice(0, 1).toUpperCase()}</span><div className="min-w-0"><h2 className="text-sm font-semibold break-words">{previewName}</h2><p className="dispatch-muted text-xs mt-1">{channelIds.length > 1 ? `${channelIds.length} Fanpage` : "Facebook · Bài viết"}</p></div></div>
      <p className="composer-preview-content">{content || "Nội dung bạn viết sẽ xuất hiện tại đây."}</p>
      {["IMAGE", "ALBUM"].includes(mediaType) && urls.map(url => <img key={url} className="composer-preview-media" src={url} alt="Ảnh đính kèm" />)}
      {["VIDEO", "REEL"].includes(mediaType) && urls[0] && <video className="composer-preview-media" src={urls[0]} controls preload="metadata" />}
      {mediaType === "LINK" && urls[0] && <p className="dispatch-muted text-xs mt-4 break-all">{urls[0]}</p>}
      <div className="composer-preview-foot"><p className="text-xs dispatch-muted">{libraryDraft ? "Chọn Fanpage và giờ đăng khi lên lịch từ kho." : when ? `Dự kiến: ${when.toLocaleString("vi-VN")}` : "Chưa chọn thời gian đăng"}</p><p className="text-xs dispatch-muted mt-3">Bản xem trước nội dung. Hiển thị thực tế trên Facebook có thể khác.</p></div>
      </section>
    </Modal>}
  </div>;
}
