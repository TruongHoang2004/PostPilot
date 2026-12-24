import { Post } from "@/lib/types";
import { postStateLabel, postTone } from "@/lib/schedule";

export function PostStatusBadge({ post }: { post: Pick<Post, "status" | "publication_unconfirmed"> }) {
  return <span className={`dispatch-status ${postTone(post)}`}><span aria-hidden="true" />{postStateLabel(post)}</span>;
}
