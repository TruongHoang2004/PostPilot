import { PostState, postStateLabel, postTone } from "@/lib/schedule";

export function PostStatusBadge({ post }: { post: PostState }) {
  return <span className={`dispatch-status ${postTone(post)}`}><span aria-hidden="true" />{postStateLabel(post)}</span>;
}
