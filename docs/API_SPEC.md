# 📡 Đặc tả RESTful API (API Specification)

Server mặc định lắng nghe tại địa chỉ `http://localhost:8080`. Tất cả các API trả về định dạng JSON (`application/json; charset=utf-8`).

Các HTTP Handlers trong `internal/api/` được phân tách rõ ràng theo từng Bounded Context:
- `system_handler.go`: `/healthz`, `/api/v1/stats`, `/api/v1/platforms`
- `channel_handler.go`: `/api/v1/channels`, `/api/v1/channels/{id}`, `/api/v1/channels/{id}/verify-token`
- `publishing_handler.go`: `/api/v1/posts` (GET có `from/to/channel_id/batch_id/limit/offset`, POST), `/api/v1/posts/bulk`, `/api/v1/posts/bulk/preview`, `/api/v1/posts/{id}` (GET, PATCH), `/api/v1/posts/{id}/publish-now`, `/api/v1/posts/{id}/cancel`, `/api/v1/posts/{id}/submit-approval`, `/api/v1/posts/{id}/review`, `/api/v1/posts/batches/{id}`
- `library_handler.go`: `/api/v1/library` (GET, POST), `/api/v1/library/{id}` (GET, PATCH, DELETE), `/api/v1/library/{id}/restore`, `/api/v1/library/{id}/schedule`
- `connect_handler.go`: `/api/v1/auth/{platform}/login`, `/api/v1/auth/{platform}/callback`
- `facebook_handler.go`: `/api/v1/auth/facebook/{signin,link,exchange-token}`, `/api/v1/webhooks/facebook`
- `media_handler.go`: `/api/v1/media/presign`, `/api/v1/media/upload`, `/api/v1/media`
- `ai_handler.go`: `/api/v1/ai/generate`
- `mcp_handler.go`, `oauth_handler.go`: `/mcp`, `/.well-known/oauth-*`, `/oauth/register|authorize|token` (chỉ bật khi có `PUBLIC_API_URL`; xem [MCP_SERVER.md](MCP_SERVER.md#remote-connector-claude-custom-connector))

---

## 1. Kiểm tra Sức khỏe & Thống kê Hệ thống (`system_handler.go`)

### `GET /healthz`
Kiểm tra trạng thái kết nối của API Server, Redis Queue và độ sâu hàng đợi hiện tại.
```bash
curl -s http://localhost:8080/healthz
```

Phản hồi có thêm `storage_provider` (`s3` hoặc `r2`) và `storage_configured` (`false` nghĩa là upload media đang trả 503 cho đến khi cấu hình đủ). Không trả về bất kỳ giá trị bí mật nào.

### `GET /api/v1/stats`
Lấy số liệu thống kê tổng quan (`total_channels`, `active_channels`, `scheduled_posts`, `queued_posts`, `published_posts`, `failed_posts`, `fast_queue_depth`, `heavy_queue_depth`, `upload_queue_depth`). Bài đang tạm hoãn vì giới hạn của nền tảng (`waiting_until`) tính vào `scheduled_posts`, không tính vào `failed_posts`.
```bash
curl -s http://localhost:8080/api/v1/stats
```

### `GET /api/v1/platforms`
Liệt kê các nền tảng server này đăng bài được và khả năng của từng nền tảng. Cần đăng nhập; mọi vai trò trong workspace đều xem được.
```json
{"platforms": [
  {"platform": "FACEBOOK", "display_name": "Facebook", "account_noun": "Page", "media_types": ["NONE", "LINK", "IMAGE", "ALBUM", "VIDEO", "REEL"], "comments": true},
  {"platform": "YOUTUBE", "display_name": "YouTube", "account_noun": "Kênh", "media_types": ["VIDEO", "REEL"], "comments": false, "own_media_only": true},
  {"platform": "TIKTOK", "display_name": "TikTok", "account_noun": "Tài khoản", "media_types": ["VIDEO", "REEL"], "comments": false, "own_media_only": true}
]}
```
YouTube và TikTok chỉ có khi server được cấu hình ứng dụng của nền tảng đó (xem mục *YouTube* và *TikTok* trong [OPERATIONS_RUNBOOK.md](OPERATIONS_RUNBOOK.md)).

`own_media_only: true` (chỉ có khi đúng) nghĩa là nền tảng chỉ nhận tệp đã tải lên PostPilot: mọi `media_urls` phải là `public_url` của một tệp trong workspace, nếu không server trả `400`.

Khi tạo bài, tạo hàng loạt (kể cả `preview`), sửa nội dung bài hoặc lên lịch từ thư viện, server trả `400` và không ghi gì nếu nền tảng của một kênh đích chưa được hỗ trợ, không hỗ trợ `media_type`, hoặc không hỗ trợ bình luận.

---

## 2. Quản lý Kênh Phát Sóng & Xác Thực Nền Tảng (`channel_handler.go` & `facebook_handler.go`)

### `POST /api/v1/channels`
Thêm hoặc cập nhật thủ công một Kênh phát sóng (`Channel`) kèm Access Token (mặc định `platform: "FACEBOOK"` nếu không truyền). Token được mã hóa AES-256-GCM trước khi lưu vào bảng `channels`. Nhập token thủ công chỉ dùng cho `FACEBOOK`; nền tảng khác trả `400`.
```bash
curl -X POST http://localhost:8080/api/v1/channels \
  -H "Content-Type: application/json" \
  -d '{
    "platform": "FACEBOOK",
    "external_id": "1029384756123",
    "name": "PostPilot Tech Community",
    "category": "Software Company",
    "access_token": "EAABsbCS1iHgBO_PERMANENT_PAGE_TOKEN"
  }'
```

### `GET /api/v1/channels`
Liệt kê danh sách các Kênh phát sóng đã kết nối (Token đã được che an toàn `EAABsb...OKEN`) kèm chỉ số Rate-Limit hiện tại.
```bash
curl -s http://localhost:8080/api/v1/channels
```

### `POST /api/v1/channels/{id}/verify-token`
Kiểm tra tức thời xem Token của Kênh phát sóng (theo `channel_id` UUID) còn hiệu lực trên nền tảng đích (thông qua `PublisherPort.VerifyToken`) hay không.
```bash
curl -X POST http://localhost:8080/api/v1/channels/<CHANNEL_UUID>/verify-token
```
Kênh có refresh token (nền tảng có access token hết hạn) được làm mới token trước khi kiểm tra:
- Kết nối tốt: `200`, `is_valid: true`, `debug_info.expires_at` là lúc refresh token hết hạn (giây Unix; `0`: không có ngày hết hạn).
- Nền tảng không trả lời hoặc chưa làm mới được: `200`, `is_valid: false`, `token_status` giữ nguyên, `error` = `token verification unavailable; check connection and retry`.
- Refresh token bị từ chối hoặc hết hạn: `200`, `is_valid: false`, `token_status: EXPIRED`; phải kết nối lại tài khoản.
- Tài khoản đã chuyển sang dùng một kênh khác (Google cho phép): như trên, thêm `account_changed: true`; phải kết nối lại bằng đúng kênh.
- Máy chủ chưa cấu hình ứng dụng của nền tảng: `500 {"error":"platform is not configured"}`.
- Nền tảng chỉ được hỏi một lần mỗi 10 phút cho một kênh, vì mọi workspace dùng chung hạn mức gọi API của PostPilot. Trong lúc đó API trả `is_valid: true` kèm `last_checked_at` nếu nền tảng đã xác nhận kết nối tốt trong 10 phút gần nhất, nếu chưa thì trả như dòng đầu. Kênh vừa kết nối lại được hỏi ngay.

### `DELETE /api/v1/channels/{id}`
Ngắt kết nối và xóa vĩnh viễn Kênh phát sóng khỏi hệ thống, tự động xóa sạch các bài viết, lịch hẹn liên quan và dọn dẹp bộ nhớ đệm Rate Limit trong Redis.
```bash
curl -X DELETE http://localhost:8080/api/v1/channels/<CHANNEL_UUID>
```
Kênh có refresh token còn được thu hồi quyền truy cập ở nền tảng:
- `200 {"channel_id", "access_revoked"}`. `access_revoked: false` nghĩa là kênh đã xoá nhưng nền tảng chưa xác nhận thu hồi: gỡ PostPilot trong phần bảo mật của tài khoản ở nền tảng.
- `409 {"error", "open_posts"}` khi còn bài `PROCESSING` hoặc `AWAITING_PLATFORM`. Thêm `?abandon=true` để vẫn xoá: PostPilot bỏ các bài đó và ghi audit log `CHANNEL_DELETE`, nhưng nền tảng có thể vẫn đăng chúng.

### `POST /api/v1/auth/facebook/exchange-token`
Đổi `short_lived_user_token` (lấy từ Graph API Explorer) sang Long-lived Token (60 ngày), sau đó tự động kéo toàn bộ danh sách Fanpage bạn quản lý kèm **Permanent Page Access Token**, mã hóa AES-256-GCM và lưu vào bảng `channels`.
```bash
curl -X POST http://localhost:8080/api/v1/auth/facebook/exchange-token \
  -H "Content-Type: application/json" \
  -d '{
    "short_lived_user_token": "EAABsbCS1iHgBO..."
  }'
```

### `GET /api/v1/auth/{platform}/login` & `GET /api/v1/auth/{platform}/callback`
Kết nối tài khoản của một nền tảng qua OAuth2. `{platform}` là mã nền tảng viết thường; hiện có `facebook` (đồng bộ toàn bộ Fanpage vào bảng `channels`), `youtube` (mỗi lần một kênh, là kênh được chọn trên trang của Google) và `tiktok` (mỗi lần một tài khoản). Nền tảng chưa hỗ trợ trả `404 {"error":"unknown platform"}`.
- `login` cần quyền OWNER/ADMIN, trả `oauth_login_url` và đặt cookie gắn lần kết nối với trình duyệt.
- `callback` là đường dẫn công khai mà nền tảng chuyển trình duyệt về; nó kiểm tra cookie, state đã ký (đúng nền tảng, đúng mục đích), state chỉ dùng một lần và quyền của người dùng. Callback của Facebook (`/api/v1/auth/facebook/callback`) cũng phục vụ đăng nhập và liên kết tài khoản Facebook.

### `GET / POST /api/v1/webhooks/facebook`
Endpoint xác minh (`hub.challenge`) và tiếp nhận sự kiện Webhook thời gian thực từ Meta.

---

## 3. Tạo Bài Viết, Lên Lịch Hẹn & Đăng Ngay (`publishing_handler.go`)

Hỗ trợ 6 định dạng `media_type` (`internal/domain/media.go`):
* `NONE`: Bài viết chỉ có văn bản (Text) -> `FAST` queue.
* `LINK`: Bài viết kèm đường dẫn chia sẻ (`link_url`) -> `FAST` queue.
* `IMAGE`: Bài viết kèm 1 ảnh đơn (`media_urls: ["https://..."]`) -> `FAST` queue.
* `ALBUM`: Bài viết kèm nhiều ảnh gom chung vào 1 post (`media_urls: ["url1", "url2", "url3"]`) -> `FAST` queue.
* `VIDEO`: Bài viết Video thường (`media_urls: ["https://.../video.mp4"]`) -> `HEAVY` queue.
* `REEL`: Bài viết Video ngắn / Reels 9:16 (`media_urls: ["https://.../reel.mp4"]`) -> `HEAVY` queue.

Dạng phản hồi của `POST /api/v1/posts`: trả **một đối tượng Post** khi chỉ giải quyết được một Fanpage (`channel_id`, hoặc `channel_ids` có một phần tử); trả **bao `{batch_id, count, posts}`** (lô `kind = FANOUT`) khi có từ hai Fanpage hoặc dùng `channel_group_id` (kể cả nhóm chỉ có một Fanpage). Bản trước luôn trả bao khi gửi `channel_ids`.

### `platform_options`: tuỳ chọn riêng của nền tảng
Một object có khoá là mã nền tảng (viết hoa). `POST /api/v1/posts`, từng item của `POST /api/v1/posts/bulk` và `/bulk/preview`, `PATCH /api/v1/posts/{id}` và bài soạn sẵn đều nhận trường này; bài đăng và bài soạn sẵn trả lại nó khi có. Facebook không có tuỳ chọn nào.
```json
{"platform_options": {"YOUTUBE": {"title": "Ba món ngon cuối tuần", "privacy": "unlisted", "made_for_kids": false, "synthetic_media": false}}}
```
| `YOUTUBE` | Giá trị |
| --- | --- |
| `title` | Bắt buộc. Một dòng, tối đa 100 ký tự, không có `<` `>` |
| `privacy` | Bắt buộc: `public`, `unlisted` hoặc `private` |
| `made_for_kids` | Bắt buộc: `true` hoặc `false`. Đây là lời khai của người đăng với YouTube nên không có giá trị mặc định |
| `synthetic_media` | `true` khi video có cảnh giống thật do AI tạo hoặc đã chỉnh sửa. Không gửi là `false` |

Với YouTube, `content` là phần mô tả: có thể để trống, tối đa 5000 byte, không có `<` `>`. Bài cần đúng một video đã tải lên PostPilot và không có `link_url`.

`TIKTOK` chỉ có `mode`, và `mode` chỉ nhận `"inbox"`; không gửi thì server tự điền. Video vào hộp thư TikTok của tài khoản, rồi chủ tài khoản viết nội dung và đăng trong app TikTok. Vì vậy `content` chỉ nằm lại trong PostPilot. Bài cần đúng một video đã tải lên PostPilot và không có `link_url`.

- Bài gửi tới nhiều nền tảng: mỗi bài chỉ giữ tuỳ chọn của nền tảng mình.
- `400` và không ghi gì: nền tảng không hỗ trợ hoặc không có tuỳ chọn, trường lạ, giá trị sai, hoặc bài thiếu trường bắt buộc của một kênh đích. Tối đa 16 KiB mỗi nền tảng.
- Bài soạn sẵn là bản nháp nên được thiếu trường; đủ hay chưa được kiểm tra khi lên lịch.
- Khi sửa, gửi `platform_options` là thay toàn bộ, không gửi là giữ nguyên. EDITOR đổi tuỳ chọn của bài thuộc nhóm bắt buộc duyệt thì bài về `PENDING_APPROVAL`, như khi đổi nội dung.

### `POST /api/v1/posts` (Hẹn giờ đăng Album nhiều ảnh)
```bash
curl -X POST http://localhost:8080/api/v1/posts \
  -H "Content-Type: application/json" \
  -d '{
    "channel_id": "<CHANNEL_UUID>",
    "content": "Bộ sưu tập công nghệ mới nhất tháng 10! 🚀 #Tech #Golang",
    "media_type": "ALBUM",
    "media_urls": [
      "https://images.unsplash.com/photo-1518770660439-4636190af475",
      "https://images.unsplash.com/photo-1526374965328-7f61d4dc18c5"
    ],
    "scheduled_at": "2026-10-18T09:00:00Z",
    "publish_now": false,
    "max_retries": 3
  }'
```

### `POST /api/v1/posts` (Đăng ngay lập tức - Publish Now)
Chỉ cần đặt `"publish_now": true`, bài viết sẽ được đẩy thẳng vào Redis Queue ưu tiên (`postpilot:queue:fast` hoặc `postpilot:queue:heavy`; bài của nền tảng mà PostPilot tự tải tệp lên được worker chuyển tiếp sang `postpilot:queue:upload`).
```bash
curl -X POST http://localhost:8080/api/v1/posts \
  -H "Content-Type: application/json" \
  -d '{
    "channel_id": "<CHANNEL_UUID>",
    "content": "Tin nóng phát sóng trực tiếp từ hệ thống tự động!",
    "media_type": "NONE",
    "publish_now": true
  }'
```

### `GET /api/v1/posts`
Liệt kê bài viết của workspace hiện tại. Tham số: `status`, `channel_id`, `batch_id`, `from`/`to` (RFC3339, khoảng nửa mở `[from, to)` theo `scheduled_at`), `limit` (mặc định 50, tối đa 500), `offset`. Có `from`/`to` thì sắp xếp tăng dần theo giờ đăng (lịch), không có thì mới nhất trước (thứ tự ổn định: `scheduled_at`, `created_at`, `id`). Mỗi bài kèm `batch_name` nếu thuộc một lô. Phản hồi trả `limit`/`offset` đã chuẩn hoá và `has_more`. Thành viên không phải OWNER/ADMIN chỉ nhận bài trên các Fanpage mình có quyền xem; giới hạn này được áp **trước** khi phân trang nên trang luôn đầy. Thay đổi so với bản cũ: `status=ALL` nghĩa là không lọc; `limit` > 200 được chấp nhận tới 500; `channel_ids` trùng lặp được gộp.
```bash
curl -s "http://localhost:8080/api/v1/posts?from=2026-11-09T17:00:00Z&to=2026-11-16T17:00:00Z&channel_id=<CHANNEL_UUID>&limit=500"
curl -s "http://localhost:8080/api/v1/posts?status=SCHEDULED&limit=200&offset=200"
```

### `POST /api/v1/posts/bulk/preview` và `POST /api/v1/posts/bulk` (Soạn & lên lịch hàng loạt)
Cùng một body cho cả hai: `preview` chỉ tính lịch và không ghi gì; `bulk` tạo toàn bộ bài trong **một transaction** (lỗi bất kỳ ⇒ không tạo bài nào). Mỗi `item` được nhân ra cho từng Fanpage đích (`channel_id` | `channel_ids` | `channel_group_id`); tối đa 100 item và 500 bài/lần. Item không có `scheduled_at` được gán giờ theo `schedule_plan`: duyệt từng ngày từ `start_date` (theo `timezone`), chỉ lấy `weekdays` cho phép, theo thứ tự `time_slots`, bỏ qua giờ đã qua và (nếu `avoid_conflicts`) giờ cách một bài đang chờ trên cùng Fanpage dưới `min_gap_minutes`. Quy tắc duyệt bài (EDITOR trên nhóm bắt buộc duyệt, `submit_for_approval`) giống `POST /api/v1/posts`; gửi `publish_now: true` cho bulk bị từ chối `400`. `name` tối đa 255 ký tự; mỗi item tối đa 10 `media_urls` và 63 206 ký tự nội dung. Tránh trùng lịch là *best-effort* (hai yêu cầu đồng thời trên cùng Fanpage vẫn có thể trùng); giờ riêng (`scheduled_at` của item) không bị kiểm tra trùng, chỉ được ghi chú nếu đã qua. Mỗi slot trả thêm `note_code` (`CONFLICTS_SKIPPED` + `note_value`, `PAST_TIME`) và preview có `warning_codes` (`OCCUPANCY_TRUNCATED`).
```bash
curl -X POST http://localhost:8080/api/v1/posts/bulk \
  -H "Authorization: Bearer <JWT>" -H "Content-Type: application/json" \
  -d '{
    "name": "Chiến dịch tháng 12",
    "channel_ids": ["<CHANNEL_A>", "<CHANNEL_B>"],
    "items": [
      {"content": "Bài 1", "media_type": "NONE"},
      {"content": "Bài 2", "media_type": "IMAGE", "media_urls": ["https://cdn.example.com/a.jpg"]},
      {"content": "Bài 3 giờ riêng", "scheduled_at": "2026-12-24T12:00:00Z"}
    ],
    "schedule_plan": {"start_date": "2026-12-01", "timezone": "Asia/Ho_Chi_Minh", "time_slots": ["09:00", "19:30"], "weekdays": [1,2,3,4,5], "min_gap_minutes": 60, "avoid_conflicts": true},
    "submit_for_approval": false,
    "max_retries": 3
  }'
```
Phản hồi `201`: `{ "batch_id", "batch": {...}, "name", "count", "posts": [...], "schedule": [{"index", "scheduled_at", "explicit", "note"}] }`. `preview` trả `200`: `{ "schedule", "warnings", "channels", "schedule_plan", "post_count" }`.

### `PATCH /api/v1/posts/{id}` (Sửa nội dung / đổi lịch)
Chỉ áp dụng cho bài `DRAFT`, `SCHEDULED`, `PENDING_APPROVAL`, `FAILED`. Bài `FAILED` chỉ quay về `SCHEDULED` (reset số lần thử) khi gửi `scheduled_at` mới; sửa mỗi nội dung thì vẫn `FAILED`. Các trường tuỳ chọn: `scheduled_at`, `content`, `link_url`, `media_type`, `media_urls`, `comments` (thay toàn bộ bình luận tự động của bài; `[]` là xoá hết; không gửi thì giữ nguyên), `platform_options` (chỉ nền tảng của bài). **Bảo toàn phê duyệt**: EDITOR (không phải OWNER/ADMIN) sửa nội dung/link/media/bình luận/tuỳ chọn của bài trên Fanpage thuộc nhóm bắt buộc duyệt sẽ đưa bài về `PENDING_APPROVAL` và xoá quyết định duyệt cũ; chỉ đổi `scheduled_at` thì giữ nguyên. Bài `DRAFT` không bị chuyển về chờ duyệt khi sửa. `scheduled_at` mới không được kiểm tra trùng lịch hay đã qua (giao diện chỉ cảnh báo); giờ đã qua sẽ được đăng ở lượt quét kế tiếp. Trả `409` nếu bài đã ở trạng thái không sửa được (kể cả khi worker vừa nhận bài), `409` nếu bài chưa rõ đã đăng hay chưa (`publication_unconfirmed`), `403` nếu không có quyền tạo bài trên Fanpage đó, `503` nếu không kiểm tra được quy tắc duyệt.
```bash
curl -X PATCH http://localhost:8080/api/v1/posts/<POST_UUID> -H "Content-Type: application/json" \
  -d '{"scheduled_at": "2026-12-05T02:30:00Z", "content": "Nội dung đã sửa"}'
```

### `GET /api/v1/posts/batches/{id}`
Thông tin lô bài (`batch`: tên, loại `BULK`/`FANOUT`, `schedule_plan`, `item_count`) và danh sách `posts` thuộc lô.

### `GET /api/v1/posts/{id}`
Xem chi tiết bài viết (`post`) và toàn bộ lịch sử `publish_logs` (`action`, `http_status`, `error_code`, `error_subcode`, `duration_ms`, `response_body`).

`post.publication_unconfirmed = true` nghĩa là yêu cầu đăng đã gửi đi nhưng không rõ bài đã công khai hay chưa. Bài như vậy không sửa/đổi lịch/gỡ lịch được. Nếu nền tảng đang giữ lần đăng thì PostPilot tự hỏi tiếp cho đến khi hết lượt thử, sau đó `publish-now` đi tiếp đúng lần đăng đó; trừ bài `NOT_CONFIRMED` bên dưới. Nếu không thì PostPilot không tự thử lại; chỉ có thể đăng lại với `resend=true` hoặc huỷ.

`post.publication_state = "NOT_CONFIRMED"` nghĩa là nền tảng đang giữ lần đăng nhưng sau 24 giờ vẫn chưa xác nhận, hoặc từ chối trả lời. PostPilot không tự làm gì nữa: người có quyền duyệt cho hỏi lại (`publish-now`, bài giữ nguyên `scheduled_at`) hoặc đăng lại (`publish-now?resend=true`).

`post.status = "AWAITING_PLATFORM"` nghĩa là nền tảng đã nhận đủ và còn đang xử lý. PostPilot tự hỏi lại tối đa 24 giờ. Trong lúc đó bài không sửa, gỡ lịch, huỷ hay đăng lại được (`409`); riêng bài TikTok thì huỷ được.

Bài TikTok còn hai giá trị `publication_state`:
- `"HANDED_OVER"` (bài `AWAITING_PLATFORM`): video đã vào hộp thư TikTok, chờ chủ tài khoản đăng trong app. Đăng xong thì bài thành `PUBLISHED`.
- `"NOT_POSTED"` (bài `FAILED`): sau 24 giờ video vẫn nằm trong hộp thư. Làm tiếp như `NOT_CONFIRMED`; đăng lại thì trong hộp thư có thêm một video nữa.

`post.waiting_until` chỉ có ở bài `FAILED` đang chờ vì nền tảng tạm không nhận thêm bài (hết hạn mức, kênh chạm giới hạn). Bài chưa hỏng: PostPilot tự thử lại vào giờ đó và không trừ lượt thử. Sửa và đổi lịch được như bài `FAILED`, trừ khi `publication_unconfirmed = true`; lúc nào cũng huỷ được. Lần thử kế tiếp muộn hơn 24 giờ kể từ giờ hẹn (hoặc giờ duyệt nếu muộn hơn) thì bài hỏng hẳn ngay, có cảnh báo.
```bash
curl -s http://localhost:8080/api/v1/posts/<POST_UUID>
```

### `POST /api/v1/posts/{id}/publish-now?sync=true`
Đăng bài `SCHEDULED` hoặc `FAILED` ngay. Mặc định bài vào hàng đợi (`202`). `?sync=true` chờ kết quả tối đa 50 giây; hết thời gian hoặc client ngắt kết nối thì lượt đăng vẫn chạy tiếp. `&resend=true` xác nhận đăng lại một bài chưa rõ kết quả (chỉ người có quyền duyệt); mỗi lần gửi lại được ghi vào audit log (`POST_RESEND`). Bài `NOT_CONFIRMED` hoặc `NOT_POSTED`: không có `resend=true` thì PostPilot chỉ hỏi nền tảng về lần đăng cũ. Có thì PostPilot cũng hỏi trước, nền tảng vẫn không xác nhận mới bỏ lần đăng cũ và đăng mới; việc này luôn qua hàng đợi (`202`). Nền tảng từng từ chối mà nay đang xử lý tiếp lần đăng cũ thì bài về `AWAITING_PLATFORM`, không đăng mới.

| Mã | Khi nào |
| --- | --- |
| `200` | `sync=true` và bài đã đăng |
| `202` | Đã vào hàng đợi, đang đăng sau 50 giây chờ, nền tảng còn đang xử lý bài (`AWAITING_PLATFORM`), nền tảng chỉ nhận tệp từ PostPilot (`own_media_only`, kể cả với `sync=true`), hoặc API đang chạy đủ 4 lượt đồng bộ |
| `409` | Bài `DRAFT`; bài đang đăng hoặc nền tảng đang xử lý; người khác vừa đăng hoặc sửa bài; bài chưa rõ kết quả, nền tảng không giữ lần đăng nào, mà thiếu `resend=true` (kèm `"publication_unconfirmed": true`); `resend=true` cho bài đang chờ được hỏi lại |
| `409` + `waiting_until`, `reason` | Cả nền tảng đang tạm ngưng nhận bài, hoặc workspace đã dùng hết phần của mình. Bài giữ nguyên, chưa vào hàng đợi |
| `502` | `sync=true` và đăng lỗi; `publication_unconfirmed` cho biết bài có thể đã công khai, kể cả khi chưa ghi được kết quả đăng |
| `503` | Không đẩy được vào hàng đợi; bài vẫn `QUEUED` và worker sẽ tự đăng sau |

```bash
curl -X POST "http://localhost:8080/api/v1/posts/<POST_UUID>/publish-now?sync=true"
```

### `POST /api/v1/posts/{id}/cancel`
Hủy lịch đăng của một bài viết đang ở trạng thái `DRAFT`, `PENDING_APPROVAL`, `REJECTED`, `SCHEDULED`, `QUEUED` hoặc `FAILED` (kiểm tra bất biến domain `Post.CanCancel()`). Bài `PROCESSING` và `AWAITING_PLATFORM` không huỷ được (`409`), trừ bài TikTok đang `AWAITING_PLATFORM`: chủ tài khoản chưa đăng thì chưa có gì công khai. Huỷ không gỡ bài đã công khai trên nền tảng, cũng không lấy lại video đã vào hộp thư TikTok; nếu video đó được đăng ngay lúc huỷ thì bài vẫn thành `PUBLISHED`. Mỗi lần huỷ được ghi vào audit log (`POST_CANCEL`, kèm trạng thái cũ và `publication_unconfirmed`).
```bash
curl -X POST http://localhost:8080/api/v1/posts/<POST_UUID>/cancel
```

---

## 3b. Bài soạn sẵn (Content Library) & Lên lịch từ lịch (`library_handler.go`)

Bài soạn sẵn là nội dung dùng lại được, gắn tuỳ chọn với một Fanpage. **Lên lịch sao chép** nội dung thành bài đăng thường (`posts`), nên sửa/xoá bài soạn sẵn sau đó không làm đổi bài đã lên lịch. Mọi truy vấn đều giới hạn theo `organization_id`; id của tổ chức khác luôn trả `404`.

| Endpoint | Mô tả |
| --- | --- |
| `GET /api/v1/library?archived=&channel_id=&q=&limit=&offset=` | `archived=false` (mặc định) = mục **Bài soạn sẵn**; `archived=true` = mục **Đã đăng** (xoá mềm). `q` tìm trong tiêu đề, nội dung và tiêu đề YouTube. `limit` ≤ 100. Trả `{items, limit, offset, has_more}`. |
| `POST /api/v1/library` | Tạo: `{title, channel_id?, content, link_url, media_type, media_urls, platform_options?}` (cùng luật nội dung như bài đăng). `201`. |
| `GET /api/v1/library/{id}` | Chi tiết. |
| `PATCH /api/v1/library/{id}` | Sửa các trường gửi lên; mục đã xoá mềm trả `409`. `channel_id: ""` bỏ gắn Fanpage. |
| `DELETE /api/v1/library/{id}` | Xoá **vĩnh viễn**. Các bài đã lên lịch từ mục này vẫn được giữ (`library_item_id` về rỗng). |
| `POST /api/v1/library/{id}/restore` | "Giữ lại": đưa mục từ **Đã đăng** về **Bài soạn sẵn** và **bỏ cờ `delete_after_publish` của các bài đang chờ đăng** thuộc mục này (cùng giao dịch), để quyết định giữ lại không bị bài khác hoàn tác. |
| `POST /api/v1/library/{id}/schedule` | Lên lịch từ bài soạn sẵn (xem dưới). |

Quyền: OWNER/ADMIN luôn được. Tạo/sửa/xoá/khôi phục cần vai trò MANAGER/APPROVER/EDITOR trên Fanpage gắn kèm (hoặc trên ít nhất một Fanpage nếu mục không gắn Fanpage); VIEWER chỉ đọc (`403` khi ghi). **Lên lịch** do quyền trên các Fanpage đích quyết định (như `POST /posts`); riêng khi đặt `delete_after_publish: true` còn cần quyền soạn bài trên Fanpage gắn kèm của mục (vì cờ này sẽ xoá mềm mục đó). Danh sách chỉ gồm mục của Fanpage người dùng được xem, cộng mục không gắn Fanpage nếu người dùng xem được ít nhất một Fanpage.

Xoá một Fanpage **không xoá** bài soạn sẵn gắn với nó: mục trở thành "mọi Fanpage" (`channel_id` về rỗng, `ON DELETE SET NULL`) và từ đó hiển thị theo quy tắc của mục không gắn Fanpage.

### `POST /api/v1/library/{id}/schedule`
```bash
curl -X POST http://localhost:8080/api/v1/library/<ITEM_ID>/schedule \
  -H "Content-Type: application/json" -H "Authorization: Bearer <TOKEN>" \
  -d '{
    "channel_ids": ["<CHANNEL_UUID>"],
    "scheduled_at": "2026-11-20T09:00:00+07:00",
    "delete_after_publish": true
  }'
```
- `scheduled_at` bắt buộc (RFC3339); `publish_now` bị từ chối (`400`). Bỏ trống mục tiêu thì dùng Fanpage gắn kèm của bài soạn sẵn.
- Dùng đúng luật của `POST /posts`: Editor trên nhóm cần duyệt → bài vào `PENDING_APPROVAL`; nhiều Fanpage/nhóm → một lô `FANOUT`.
- `delete_after_publish: true`: khi **bài đăng đầu tiên mang cờ này đăng thành công**, mục bài soạn sẵn được **xoá mềm** (`archived_at`) sang mục **Đã đăng** (cùng giao dịch với `MarkPostPublished`, đăng lại không đếm trùng). Không đặt cờ: mục vẫn ở thư viện, chỉ tăng `publish_count`/`last_published_at`.
- Phản hồi `201`: `{count, posts}` (thêm `batch_id` chỉ khi nhiều Fanpage/nhóm tạo lô `FANOUT`); mỗi post có `library_item_id` và `delete_after_publish`. Mục đã xoá mềm trả `409`.
- Khi `MarkPostPublished` ghi nhận đã đăng, việc cập nhật bài soạn sẵn chạy trong savepoint: nếu phần này lỗi thì bài **vẫn là `PUBLISHED`** (chỉ ghi cảnh báo), vì bài đã lên Facebook.

## 4. Upload Media (`media_handler.go`) & AI Content (`ai_handler.go`)

> **Nhà cung cấp lưu trữ:** `STORAGE_PROVIDER=s3` (mặc định, MinIO/AWS S3 qua `S3_*`) hoặc `r2` (Cloudflare R2 qua `R2_*`, xem [DEPLOY_VPS.md](DEPLOY_VPS.md#cloudflare-r2-tùy-chọn)). Khi chưa cấu hình đủ, cả hai endpoint dưới đây trả `503 {"error":"object storage is not configured"}` và API vẫn chạy bình thường.

### `POST /api/v1/media/upload`
Upload trực tiếp file ảnh/video qua `multipart/form-data` lên kho đối tượng (MinIO/S3/Cloudflare R2). **Không có fallback lưu local**: lỗi hoặc chưa cấu hình thì trả lỗi (`502`/`503`).

### `POST /api/v1/media/presign`
Sinh đường dẫn Presigned PUT URL chuẩn AWS Signature V4 để Frontend/Client đẩy thẳng file ảnh hoặc video lên MinIO / AWS S3 / Cloudflare R2.
```bash
curl -X POST http://localhost:8080/api/v1/media/presign \
  -H "Content-Type: application/json" \
  -d '{
    "file_name": "promo_reel.mp4",
    "mime_type": "video/mp4",
    "file_size_bytes": 15728640
  }'
```
Sau khi nhận được `upload_url` và `public_url`, upload file bằng lệnh:
```bash
curl -X PUT "<UPLOAD_URL>" --upload-file ./promo_reel.mp4
```
Và truyền `public_url` vào trường `media_urls` khi tạo bài đăng!

### `POST /api/v1/ai/generate`
Gọi Google Gemini API để tự động viết nội dung bài đăng theo chủ đề và giọng văn.
```bash
curl -X POST http://localhost:8080/api/v1/ai/generate \
  -H "Content-Type: application/json" \
  -d '{
    "topic": "Ra mắt giải pháp tự động hóa doanh nghiệp bằng AI",
    "tone": "chuyên nghiệp, truyền cảm hứng, kêu gọi hành động mạnh mẽ"
  }'
```
