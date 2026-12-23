-- Published reels stored the post_id of the Reels "finish" step. Graph resolves that id as a legacy status:
-- reading it or commenting on it fails with code 12, also in the "{page_id}_{post_id}" form. The reel's
-- video id (from the "start" step, logged in the finish request summary) is the object Graph serves, so
-- point published reels at it. Reels published from now on store the video id directly.
UPDATE posts p
SET external_post_id = v.video_id, updated_at = NOW()
FROM (
    SELECT DISTINCT ON (l.post_id) l.post_id, substring(l.request_summary FROM 'video_id=([0-9]+)') AS video_id
    FROM publish_logs l
    WHERE l.action = 'REEL_UPLOAD_FINISH' AND l.http_status = 200
    ORDER BY l.post_id, l.created_at DESC
) v
WHERE p.id = v.post_id
  AND p.media_type = 'REEL'
  AND p.status = 'PUBLISHED'
  AND v.video_id IS NOT NULL
  AND p.external_post_id <> v.video_id;
