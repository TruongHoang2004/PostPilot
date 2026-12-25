"use client";

import React, { useEffect, useRef, useState } from "react";
import { Channel, Post, PublishLog } from "@/lib/types";
import { api } from "@/lib/api";
import { formatDate } from "@/lib/utils";
import { postPath } from "@/lib/links";
import { X, ExternalLink, AlertCircle, CalendarClock, ChevronDown, Link2, MessageCircle, Pencil, Wrench } from "lucide-react";
import { useOrg } from "@/context/OrgContext";
import { Modal } from "./Modal";
import { PostCommentList, toCommentViews } from "./PostCommentList";
import { PostStatusBadge } from "./PostStatusBadge";
import { PlatformOptionList } from "./PlatformOptionsFields";
import { useDialog } from "@/context/DialogContext";
import { AUTHOR_ROLES, cancelNote, clickResult, formatDayLong, formatTime, formatTimeAndDay, isActiveStatus, isCancellable, isEditable, isWaiting, lastError, mediaLabels, nextTryText, postStateLabel, resendQuestion, SendAction, sendActions, showsError, willDeleteAfterPublish } from "@/lib/schedule";
import { channelLabel, freshFile, platformName, publicLink, stepFailed } from "@/lib/platforms";

interface PostDetailModalProps {
  channels: Channel[];
  postId: string | null;
  /** Changes whenever the page renews its data: a post in flight changes without a click here. */
  refreshToken: number;
  onClose: () => void;
  onRefresh: () => void;
  /** Opens the composer on this post. */
  onEdit: (post: Post) => void;
}

export function PostDetailModal({ postId, channels, refreshToken, onClose, onRefresh, onEdit }: PostDetailModalProps) {
  const { confirm, alert, toast } = useDialog();
  const { canManageOrg, channelRoles, currentOrg } = useOrg();
  const [loading, setLoading] = useState(true);
  const [post, setPost] = useState<Post | null>(null);
  const [logs, setLogs] = useState<PublishLog[]>([]);
  const [error, setError] = useState<string | null>(null);
  const [publishing, setPublishing] = useState(false);
  const [retryingComments, setRetryingComments] = useState(false);
  const [actionMessage, setActionMessage] = useState("");
  const [visit] = useState(() => Date.now().toString(36));   // see freshFile

  useEffect(() => {
    if (!postId) return;
    setLoading(true);
    setError(null);
    api
      .getPostDetail(postId)
      .then((data) => {
        setPost(data.post);
        setLogs(data.publish_logs || []);
      })
      .catch((err) => {
        setError(err.message === "post not found" ? "Không tìm thấy bài này trong workspace." : err.message || "Không thể tải chi tiết bài viết");
      })
      .finally(() => {
        setLoading(false);
      });
  }, [postId]);

  const asked = useRef(0); // the newest question: an older answer never replaces a newer one
  const resent = useRef(false); // the click whose result is still open was to send the post again
  const resultOf = (now: Post): string => {
    const text = clickResult(now, platformName(now.platform), resent.current);
    if (now.status !== "QUEUED" && now.status !== "PROCESSING") resent.current = false;
    return text;
  };
  useEffect(() => {
    if (!post || publishing || !isActiveStatus(post.status)) return;
    const question = ++asked.current;
    api.getPostDetail(post.id).then(data => {
      if (question !== asked.current) return;
      if (data.post.status !== post.status) setActionMessage(resultOf(data.post));
      setPost(data.post);
      setLogs(data.publish_logs || []);
    }).catch(() => { /* the next renewal asks again */ });
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [refreshToken]);

  if (!postId) return null;

  const copyLink = async () => {
    try { await navigator.clipboard.writeText(window.location.origin + postPath(postId, currentOrg?.id || "")); toast("Đã sao chép link.", "success"); }
    catch { alert({ title: "Chưa sao chép được", message: "Trình duyệt không cho phép truy cập bộ nhớ tạm.", variant: "warning" }); }
  };

  const handlePublishNow = async ({ sync, resend, question }: SendAction) => {
    if (!post) return;
    const isRetry = question === "retry";
    const platform = platformName(post.platform);
    const again = resendQuestion(post, platform);
    const ok = !question || await confirm(question === "resend" ? { ...again, confirmText: again.title, variant: "warning" } : {
      title: isRetry ? "Thử lại đăng bài" : "Xác nhận phát sóng ngay",
      message: isRetry
        ? (sync ? `Hệ thống sẽ đăng lại bài viết này lên ${platform} ngay bây giờ. Tiếp tục?` : "Bài viết sẽ được đưa lại vào hàng đợi để đăng. Tiếp tục?")
        : `Hệ thống sẽ đẩy bài viết này lên ${platform} ngay lập tức. Tiếp tục?`,
      confirmText: isRetry ? "Thử lại" : "Đăng ngay",
      variant: "info",
    });
    if (!ok) return;

    setPublishing(true);
    asked.current++;
    resent.current = resend;
    try {
      await api.publishPostNow(post.id, sync, resend);
      const updated = await api.getPostDetail(post.id);
      setPost(updated.post);
      setLogs(updated.publish_logs || []);
      setActionMessage(updated.post.status === "PUBLISHED" ? "Bài viết đã được đăng." : resultOf(updated.post) || "Đã gửi yêu cầu. Xem trạng thái trong lịch đăng.");
      onRefresh();
    } catch (err: any) {
      resent.current = false;
      // The attempt may have changed the post: without its new state the next click would ask the wrong question.
      const current = await api.getPostDetail(post.id).catch(() => null);
      const now = current?.post;
      if (current) {
        setPost(current.post);
        setLogs(current.publish_logs || []);
        onRefresh();
      }
      if (err.waitingUntil) alert({ title: "Tạm hoãn", message: `Chưa đăng được: ${err.reason}. Thử lại sau ${formatTimeAndDay(new Date(err.waitingUntil))}.`, variant: "info" });
      else alert({
        title: now?.publication_unconfirmed ? postStateLabel(now) : "Lỗi khi đăng bài",
        message: err.message || "Không xác định",
        variant: "danger",
      });
    } finally {
      setPublishing(false);
    }
  };

  const handleRetryComments = async () => {
    if (!post) return;
    setRetryingComments(true);
    try {
      const res = await api.retryPostComments(post.id);
      setPost(res.post);
      setLogs(res.publish_logs || []);
      if (res.still_failed > 0) {
        toast(`${res.still_failed} bình luận vẫn chưa đăng được. Xem lỗi bên dưới.`, "danger");
      } else {
        toast(res.tried > 0 ? "Đã đăng lại các bình luận lỗi." : "Không còn bình luận nào lỗi.", "success");
      }
    } catch (err: any) {
      alert({ title: "Không thử lại được bình luận", message: err.message || "Không xác định", variant: "danger" });
    } finally {
      setRetryingComments(false);
    }
  };

  const handleCancel = async () => {
    if (!post) return;
    const note = cancelNote(post, platformName(post.platform), "hủy");
    const ok = await confirm({
      title: "Hủy bài viết",
      message: note ? `${note} Hủy bài?` : "Bạn có chắc chắn muốn hủy bài viết này không? Bài sẽ không được đăng theo lịch này.",
      confirmText: "Hủy bài viết",
      variant: "danger",
    });
    if (!ok) return;

    asked.current++;
    try {
      await api.cancelPost(post.id);
      const updated = await api.getPostDetail(post.id);
      setPost(updated.post);
      setActionMessage("Đã hủy lịch đăng bài viết.");
      onRefresh();
    } catch (err: any) {
      alert({
        title: "Lỗi khi hủy bài",
        message: err.message,
        variant: "danger",
      });
    }
  };

  const role = post ? channelRoles[post.channel_id] : undefined;
  const canAuthor = canManageOrg || AUTHOR_ROLES.includes(role || "");
  const canPublish = canManageOrg || ["MANAGER", "APPROVER"].includes(role || "");
  const actions = post && canPublish ? sendActions(post) : [];
  const editable = post && (isEditable(post) || post.status === "REJECTED");
  const cancellable = post && ["SCHEDULED", "FAILED", "AWAITING_PLATFORM"].includes(post.status) && isCancellable(post);
  const mediaUrls = (post?.media_urls || []).map(url => freshFile(post?.platform, url, visit));
  const comments = toCommentViews(post?.comments);
  const pageName = post?.channel_name || "Kênh";
  const link = publicLink(post?.platform, post?.external_post_id);
  const when = post && new Date(post.status === "PUBLISHED" && post.published_at ? post.published_at : post.scheduled_at);
  const isVideo = (url: string) => /\.(mp4|mov|webm|m4v)/i.test(url) || ((post?.media_type === "VIDEO" || post?.media_type === "REEL") && url === mediaUrls[0]);

  return (
    <Modal labelledBy="post-detail-heading" onClose={onClose}>
      <section className={`dispatch-panel detail-modal ${mediaUrls.length ? "" : "no-media"}`}>
        <header className="detail-head">
          <h2 id="post-detail-heading">Chi tiết bài viết</h2>
          {post && <PostStatusBadge post={post} />}
          <button type="button" className="dispatch-icon-button" aria-label="Sao chép link bài viết" title="Sao chép link" onClick={() => void copyLink()}><Link2 size={18} /></button>
          <button type="button" className="dispatch-icon-button" aria-label="Đóng chi tiết bài viết" onClick={onClose}><X size={20} /></button>
        </header>

        <div className="detail-body">
          {loading ? <p className="dispatch-muted detail-loading" role="status">Đang tải bài viết…</p>
            : error ? <p className="dispatch-error" role="alert">{error}</p>
            : post && when ? <>
              {isWaiting(post) ? <div className="detail-alert info" role="status"><CalendarClock size={17} aria-hidden="true" /><div><strong>{postStateLabel(post)}</strong><p>{nextTryText(post)}</p></div></div>
                : showsError(post) && <div className="detail-alert" role="alert"><AlertCircle size={17} aria-hidden="true" /><div><strong>{post.publication_unconfirmed ? postStateLabel(post) : post.status === "FAILED" ? "Bài chưa đăng được" : "Lần đăng gần nhất gặp lỗi"}</strong><p>{lastError(post, platformName(post.platform))}</p></div></div>}

              <div className="detail-columns">
                {mediaUrls.length > 0 && <div className={`detail-media ${mediaUrls.length > 1 ? "many" : ""}`}>
                  {mediaUrls.map((url, i) => isVideo(url)
                    ? <video key={url} src={url} controls preload="metadata" />
                    : <a key={url} href={url} target="_blank" rel="noreferrer"><img src={url} alt={`Ảnh ${i + 1}`} /></a>)}
                </div>}

                <div className="detail-main">
                  <div className="detail-page">
                    <span className="dispatch-avatar" aria-hidden="true">{pageName.slice(0, 1).toUpperCase()}</span>
                    <div><strong>{channelLabel({ name: pageName, platform: post.platform || "FACEBOOK" }, channels)}</strong><p><CalendarClock size={13} aria-hidden="true" />{post.status === "PUBLISHED" ? "Đã đăng" : "Hẹn đăng"} {formatTime(when)}, {formatDayLong(when)}</p></div>
                    {link && <a className="dispatch-button" href={link} target="_blank" rel="noreferrer">Xem trên {platformName(post.platform)}<ExternalLink size={14} aria-hidden="true" /></a>}
                  </div>

                  <p className="detail-content">{post.content || <span className="dispatch-muted">Không có văn bản</span>}</p>
                  {post.link_url && <a className="detail-link" href={post.link_url} target="_blank" rel="noreferrer">{post.link_url}</a>}
                  <PlatformOptionList platform={post.platform} options={post.platform_options} />
                  {post.library_item_id && <p className="dispatch-note">Lên lịch từ Kho nội dung{willDeleteAfterPublish(post) ? " · sẽ xoá mềm sang mục Đã đăng sau khi đăng" : post.delete_after_publish && post.status === "PUBLISHED" ? " · đã được đặt xoá mềm sau khi đăng (xem mục Đã đăng của Kho nội dung)" : " · giữ lại trong Kho nội dung"}.</p>}

                  <section className="detail-comments" aria-labelledby="detail-comments-heading">
                    <h3 id="detail-comments-heading"><MessageCircle size={16} aria-hidden="true" />Bình luận tự động ({comments.length})</h3>
                    {comments.length === 0 ? <p className="dispatch-muted text-sm">Bài này không có bình luận tự động.</p> : <PostCommentList pageName={pageName} comments={comments} />}
                    {canPublish && post.status === "PUBLISHED" && comments.some(c => c.status === "FAILED") && <button type="button" className="dispatch-button" onClick={handleRetryComments} disabled={retryingComments}>{retryingComments ? "Đang đăng lại bình luận…" : "Thử lại bình luận lỗi"}</button>}
                  </section>
                </div>
              </div>

              <details className="detail-tech">
                <summary><Wrench size={15} aria-hidden="true" />Thông tin kỹ thuật<ChevronDown size={16} aria-hidden="true" /></summary>
                <dl>
                  <div><dt>Định dạng</dt><dd>{mediaLabels[post.media_type] || post.media_type}</dd></div>
                  <div><dt>Hàng đợi</dt><dd>{post.queue_tier}</dd></div>
                  <div><dt>Số lần thử lại</dt><dd>{post.retry_count} / {post.max_retries}</dd></div>
                  {post.last_error_code ? <div><dt>Mã lỗi</dt><dd>{post.last_error_code}</dd></div> : null}
                  {post.batch_name && <div><dt>Lô bài</dt><dd>{post.batch_name}</dd></div>}
                  <div><dt>ID bài PostPilot</dt><dd>{post.id}</dd></div>
                  {post.external_post_id && <div><dt>ID bài {platformName(post.platform)}</dt><dd>{post.external_post_id}</dd></div>}
                </dl>
                <h3>Nhật ký đăng bài ({logs.length})</h3>
                {logs.length === 0 ? <p className="dispatch-muted text-xs">Chưa có nhật ký.</p>
                  : <ol className="detail-logs">{logs.map(log => {
                    return <li key={log.id}>
                      <div><span className={`dispatch-status ${stepFailed(log) ? "danger" : "success"}`}>HTTP {log.http_status || "ERR"}</span><strong>{log.action || "Đăng bài"}</strong><span className="dispatch-muted">Lần thử {log.attempt_number} · {log.duration_ms}ms · {formatDate(log.created_at)}</span></div>
                      {(log.response_body || log.error_code) && <code>{log.error_code ? `[Code ${log.error_code}] ` : ""}{log.response_body || log.request_summary}</code>}
                    </li>;
                  })}</ol>}
              </details>
            </> : null}
        </div>

        {actionMessage && <p role="status" className="detail-message">{actionMessage}</p>}
        {post && ((canAuthor && (editable || cancellable)) || actions.length > 0) && <footer className="detail-foot">
          {canAuthor && editable && <button type="button" className="dispatch-button" onClick={() => onEdit(post)}><Pencil size={15} aria-hidden="true" />{post.status === "REJECTED" ? "Sửa và gửi duyệt lại" : "Sửa / đổi lịch"}</button>}
          {canAuthor && cancellable && <button type="button" className="dispatch-button danger" onClick={handleCancel}>Hủy lịch đăng</button>}
          {actions.length > 0 && <div>
            {actions.map((action, i) => {
              const main = i === actions.length - 1;
              return <button key={action.label} type="button" className={`dispatch-button${main ? " primary" : ""}`} onClick={() => handlePublishNow(action)} disabled={publishing}>{!publishing ? action.label : main ? "Đang xử lý…" : "Đang gửi…"}</button>;
            })}
          </div>}
        </footer>}
      </section>
    </Modal>
  );
}
