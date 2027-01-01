import { optionsToSend } from "./options";
import { fromLocalInputValue, isWaiting, postDate, toLocalInputValue } from "./schedule";
import { CommentInput, LibraryItem, MediaType, PlatformOptions, Post, PostPatch } from "./types";

/** What the form of a post shows; no comments while they are not loaded. */
export interface PostForm { content: string; mediaType: MediaType; urls: string[]; scheduledAt: string; options: PlatformOptions; comments?: CommentInput[] }

/** The addresses a form shows for a stored post. */
export const mediaInputs = (source?: LibraryItem | Post): string[] => !source ? [] : source.media_type === "LINK" ? (source.link_url ? [source.link_url] : []) : source.media_urls || [];

/** What the form shows otherwise than a post has it. */
export function changesFrom(post: Post, itsComments: CommentInput[], form: PostForm): PostPatch {
  const { mediaType, urls } = form, content = form.content.trim(), at = fromLocalInputValue(form.scheduledAt), patch: PostPatch = {};
  if (content !== post.content.trim()) patch.content = content;
  if (mediaType !== post.media_type || JSON.stringify(urls) !== JSON.stringify(mediaInputs(post))) {
    patch.media_type = mediaType; patch.link_url = mediaType === "LINK" ? urls[0] : ""; patch.media_urls = mediaType !== "LINK" ? urls : [];
  }
  if (form.comments && JSON.stringify(form.comments) !== JSON.stringify(itsComments)) patch.comments = form.comments;
  const options = optionsToSend(post.platform_options, form.options);
  if (options) patch.platform_options = options;
  if (at && form.scheduledAt !== toLocalInputValue(postDate(post))) patch.scheduled_at = at.toISOString();
  return patch;
}

/**
 * What is left to send after a save that failed: it may have arrived all the same. So everything this person has touched
 * is compared with the post as it is now. The rest is left alone, somebody else may have changed it.
 */
export function changesLeft(now: Post, itsComments: CommentInput[], form: PostForm, touched: PostPatch): PostPatch {
  return Object.fromEntries(Object.entries(changesFrom(now, itsComments, form)).filter(([field]) => field in touched));
}

/** Why a form that was read again cannot be saved any more: what others have done with the post since it was opened. */
export const endedBy = (opened: Post, now: Post): string =>
  now.status === "CANCELLED" ? "Bài đã hủy"
  : now.status === "REJECTED" && now.reviewed_at !== opened.reviewed_at ? ["Bài bị từ chối", now.rejection_note].filter(Boolean).join(": ") : "";

/**
 * The request behind the button of the form; none: a save that failed had arrived. The button goes by the post as it was
 * opened, and so does this: where the post has moved on since, the server refuses and says why. Only a post that waits for
 * its approval already, because a failed submission had arrived, is not submitted again.
 */
export const requestOf = (opened: Post, now: Post, patch: PostPatch): "submit" | "update" | "none" =>
  opened.status === "REJECTED" && now.status !== "PENDING_APPROVAL" ? "submit" : Object.keys(patch).length > 0 ? "update" : "none";

/** What the person is told after a save, by the post as it is then. */
export const saveResult = (opened: Post, saved: Post): string =>
  opened.status === "REJECTED" ? "Đã gửi bài vào hộp phê duyệt."
  : saved.status === "PENDING_APPROVAL" && opened.status !== "PENDING_APPROVAL" ? "Đã lưu. Bài quay về chờ duyệt vì nội dung thay đổi."
  : saved.status === "FAILED" && !saved.publication_unconfirmed && !isWaiting(saved) ? "Đã lưu. Bài vẫn ở trạng thái lỗi: đổi giờ hoặc bấm thử lại để đăng."
  : opened.status === "FAILED" && saved.status === "SCHEDULED" ? "Đã đổi lịch; bài sẽ được thử đăng lại vào giờ mới." : "Đã lưu thay đổi.";
