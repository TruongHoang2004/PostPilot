import { CheckCircle2, Clock, XCircle } from "lucide-react";
import { PostComment } from "@/lib/types";

/** What the list needs of a comment; drafts in the composer have no status yet. */
export interface CommentView { key: string; content: string; images: string[]; status?: PostComment["status"]; error?: string }

export const toCommentViews = (comments: PostComment[] = []): CommentView[] =>
  comments.map(c => ({ key: c.id, content: c.content, images: (c.attachments || []).flatMap(a => a.url ? [a.url] : []), status: c.status, error: c.error }));

const STATUS = {
  POSTED: { label: "Đã đăng", tone: "success", Icon: CheckCircle2 },
  PENDING: { label: "Chờ đăng", tone: "neutral", Icon: Clock },
  FAILED: { label: "Không đăng được", tone: "danger", Icon: XCircle },
};

/** Comments as they appear under the post, written by the Page itself. */
export function PostCommentList({ pageName, comments }: { pageName: string; comments: CommentView[] }) {
  return <ol className="comment-list" tabIndex={0} aria-label="Danh sách bình luận">
    {comments.map(c => {
      const status = c.status && STATUS[c.status];
      return <li key={c.key}>
        <span className="comment-avatar" aria-hidden="true">{pageName.slice(0, 1).toUpperCase()}</span>
        <div className="comment-body">
          <div className="comment-bubble"><strong>{pageName}</strong>{c.content && <p>{c.content}</p>}</div>
          {c.images.map(url => <a key={url} href={url} target="_blank" rel="noreferrer"><img className="comment-image" src={url} alt="Ảnh đính kèm bình luận" /></a>)}
          {status && <span className={`dispatch-status ${status.tone}`}><status.Icon size={12} aria-hidden="true" />{status.label}</span>}
          {c.status === "FAILED" && c.error && <details className="comment-error"><summary>Xem lỗi</summary><p>{c.error}</p></details>}
        </div>
      </li>;
    })}
  </ol>;
}
