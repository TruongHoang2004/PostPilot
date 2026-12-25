# 🛠 Sổ tay Vận hành & Đưa lên Cloud (Operations Runbook)

Tài liệu này hướng dẫn cách vận hành, giám sát, xử lý sự cố và mở rộng quy mô hệ thống **PostPilot** trên môi trường Cloud / VPS.

---

## 1. Danh sách Kiểm tra trước khi lên Production (Cloud Checklist)

1. **Sinh khóa `TOKEN_ENCRYPTION_KEY` mới (32 bytes / 64 ký tự hex):**
   ```bash
   openssl rand -hex 32
   ```
   Cập nhật giá trị này vào biến môi trường của cả `api` và `worker`. *(Lưu ý: Không làm mất khóa này vì toàn bộ Access Token trong bảng `channels` được mã hóa bằng nó).*
2. **Lưu trữ Media công khai (Public S3 / CDN):**
   * Khi chạy trên Cloud, nền tảng mạng xã hội (như Meta Graph API) cần tải được file ảnh/video từ các đường dẫn trong `media_urls`.
   * Do đó, hãy trỏ `S3_ENDPOINT` và `S3_PUBLIC_BASE_URL` tới **AWS S3**, hoặc **MinIO có gắn tên miền HTTPS công khai** (ví dụ: `https://api-postpilot.hexta.org/fb-media`); hoặc chuyển sang **Cloudflare R2** bằng `STORAGE_PROVIDER=r2` + `R2_*` (xem mục *Cloudflare R2* trong [DEPLOY_VPS.md](DEPLOY_VPS.md)). Trạng thái hiện tại xem ở `GET /healthz` (`storage_provider`, `storage_configured`).
3. **Bật Cảnh báo Telegram (`TELEGRAM_BOT_TOKEN` & `TELEGRAM_CHAT_ID`):**
   * Nhắn tin cho `@BotFather` trên Telegram để tạo Bot và lấy `TELEGRAM_BOT_TOKEN`.
   * Thêm Bot vào nhóm vận hành và điền `TELEGRAM_CHAT_ID` vào `.env`.

---

## 2. Bảng Tra cứu Mã lỗi & Cách Hệ thống Tự Xử lý (qua `PublisherError`)

Adapter Facebook (`internal/platform/facebook/errors.go`) cài đặt giao diện `domain.PublisherError` để Worker xử lý tự động:

| Mã lỗi (`error_code`) | Tên lỗi từ Meta | Phân loại (`PublisherError`) | Hành động tự động của Worker |
| :---: | :--- | :---: | :--- |
| **`1`, `2`** | Unknown / Service temporarily unavailable | `IsRetryable() = true` | Tự động thử lại theo Exponential Backoff (1p -> 5p -> 15p). |
| **`4`, `17`, `32`, `613`** | Application / Page request limit reached | `IsRateLimited() = true` | Lưu trạng thái chạm trần vào Redis (`postpilot:ratelimit:channel:<id>`), lùi lịch đăng để chờ hồi phục quota. |
| **`190`, `102`** | Invalid OAuth 2.0 Access Token | `IsTokenExpired() = true` | Đánh dấu Kênh (`channels.token_status`) sang trạng thái `EXPIRED`, dừng retry bài đó và bắn cảnh báo Telegram ngay lập tức. |
| **`10`, `200`** | Permission denied (`pages_manage_posts` missing) | `IsRetryable() = false` | Đánh dấu bài viết `FAILED`, ghi rõ thiếu quyền trong `publish_logs`. |
| **`368`** | Temporarily blocked for policies violations | `IsRetryable() = false` | Kênh bị hạn chế đăng bài do vi phạm tiêu chuẩn cộng đồng. Dừng retry và báo Telegram. |

---

## 3. Mở rộng Quy mô (Scaling) khi số lượng Kênh phát sóng tăng lớn

Khi bạn quản lý từ **100 đến 1.000+ Kênh (`Channel`)** hoặc đăng hàng ngàn video mỗi ngày:
* **Scale ngang số lượng container Worker:**
  ```bash
  docker compose up -d --scale worker=4
  ```
  Nhờ cơ chế `SELECT ... FOR UPDATE SKIP LOCKED` trên PostgreSQL và `BRPOP` nguyên tử trên Redis (`postpilot:queue:fast` & `postpilot:queue:heavy`), các container `worker` sẽ tự động chia tải với nhau mà không đăng trùng bài: job lặp bị bỏ vì id lượt đăng (`publish_run`) chỉ dùng được một lần.
* **Tăng độ song song trong mỗi Worker:**
  Điều chỉnh biến môi trường:
  ```env
  FAST_WORKER_CONCURRENCY=10
  HEAVY_WORKER_CONCURRENCY=4
  UPLOAD_WORKER_CONCURRENCY=4
  ```
  `UPLOAD_WORKER_CONCURRENCY` là số tệp mỗi worker tự tải lên nền tảng cùng lúc (hàng đợi `postpilot:queue:upload`); chỉ chạy khi có nền tảng cần nó.

---

## 4. Các Lệnh Kiểm tra & Khắc phục Sự cố Thường dùng

PostgreSQL và Redis ở production là container `shared-postgres` và `shared-redis` trên máy dữ liệu; khi chạy local bằng `docker-compose.yml` là `fbposter-postgres` và `fbposter-redis`.

* **Kiểm tra trạng thái các bản Migration:**
  ```bash
  docker compose run --rm migrate /app/fb-migrate status
  ```
* **Xem log thời gian thực của Worker:**
  ```bash
  docker compose logs -f worker
  ```
* **Truy vấn trực tiếp các bài viết bị lỗi trong PostgreSQL:**
  ```bash
  docker exec -it shared-postgres psql -U fbposter -d fb_autoposter -c \
    "SELECT id, channel_id, status, retry_count, last_error_code, last_error_message FROM posts WHERE status = 'FAILED';"
  ```

## Bài kẹt và bài chưa rõ kết quả

Worker tự phục hồi mỗi phút, không cần sửa tay trong database:

| Tình huống | Sau | Worker làm gì |
| --- | --- | --- |
| `PROCESSING`, tiến trình đăng đã chết | 5 phút | `FAILED`, chưa rõ kết quả, cảnh báo "Chưa rõ đã đăng hay chưa" |
| `PROCESSING`, tiến trình đăng đã chết, nền tảng đang giữ lần đăng (có publish handle) | 5 phút | Hẹn thử lại và tiếp tục đúng lần đăng đó, không cảnh báo; hết lượt thử thì như dòng trên. Nếu đó là lượt *Kiểm tra lại* hoặc *Đăng lại* mới hỏi nền tảng thì không hẹn gì, bài giữ nguyên như trước khi bấm, có cảnh báo |
| `AWAITING_PLATFORM`, nền tảng chưa xong | 24 giờ | `FAILED`, chưa rõ kết quả, cảnh báo "chưa xác nhận sau 24 giờ" |
| `QUEUED`, job bị mất | 10 phút | Đẩy lại job |
| `QUEUED`, trễ hơn 24 giờ | 10 phút | `FAILED`, cảnh báo ở khâu "Hàng đợi"; chưa gửi gì, có thể đăng lại. Bài chỉ đang chờ hỏi lại nền tảng thì được đẩy lại job |

Khi nhận "Chưa rõ đã đăng hay chưa": mở kênh và tìm bài. Bài **chưa** có thì bấm *Đăng lại* (hoặc `publish-now?resend=true`). Bài **đã** có thì huỷ bài trong PostPilot; huỷ không gỡ bài trên kênh. Nếu có nút *Kiểm tra lại*: nút đó chỉ hỏi nền tảng, không gửi gì; *Đăng lại* cũng hỏi trước và chỉ gửi bài mới khi nền tảng vẫn không xác nhận. Ai đã gửi lại hoặc huỷ: xem audit log (`POST_RESEND`, `POST_CANCEL`).

Xem các bài này:
```bash
docker exec -it shared-postgres psql -U fbposter -d fb_autoposter -c \
  "SELECT id, channel_id, status, updated_at, last_error_message FROM posts WHERE (outcome_unknown OR encrypted_publish_handle <> '') AND status IN ('FAILED','QUEUED');"
```

Xem các bài nền tảng đang xử lý:
```bash
docker exec -it shared-postgres psql -U fbposter -d fb_autoposter -c \
  "SELECT id, channel_id, awaiting_since, next_poll_at FROM posts WHERE status = 'AWAITING_PLATFORM' ORDER BY awaiting_since;"
```

Bài đứng yên ở `AWAITING_PLATFORM` thường do kênh mất kết nối: kết nối lại kênh trong 24 giờ thì PostPilot hỏi tiếp. Lỗi `publish handle could not be decrypted` nghĩa là `TOKEN_ENCRYPTION_KEY` không phải khoá đã mã hoá bài; đặt lại đúng khoá thì bài chạy tiếp.

Log `The post is on the platform twice` hoặc `could not be stored` (mức ERROR) kèm id của nền tảng: cần đối chiếu bằng tay.

## Bài tạm hoãn vì giới hạn của nền tảng

Studio hiện *Tạm hoãn* kèm giờ thử lại. Không cần làm gì: bài tự đăng khi nền tảng nhận lại. Phải chờ hơn 1 giờ thì Telegram báo một lần cho mỗi đợt chờ. Lần thử kế tiếp muộn hơn 24 giờ kể từ giờ hẹn thì bài hỏng hẳn ngay và có cảnh báo.

```bash
docker exec -it shared-postgres psql -U fbposter -d fb_autoposter -c \
  "SELECT id, channel_id, next_retry_at, last_error_message FROM posts WHERE status = 'FAILED' AND last_error_code = 429 AND next_retry_at IS NOT NULL ORDER BY next_retry_at;"
docker exec -it shared-redis sh -c 'REDISCLI_AUTH=$REDIS_PASSWORD redis-cli --scan --pattern "postpilot:hold:*"'
docker exec -it shared-redis sh -c 'REDISCLI_AUTH=$REDIS_PASSWORD redis-cli GET postpilot:hold:platform:<NỀN TẢNG>'
```

Số đầu tiên của giá trị là lúc hết chờ (Unix, giây). Khoá còn thêm 1 giờ sau đó, nên có khoá chưa chắc là đang chờ.

Đã xử lý xong nguyên nhân (ví dụ được tăng hạn mức) mà không muốn chờ:

* Một bài, khi chỉ kênh của nó bị giới hạn: bấm *Thử lại ngay*. Các bài khác giữ giờ đã hẹn.
* Mọi bài của một kênh hoặc cả nền tảng: xoá giờ chờ trong Redis, rồi cho các bài thử lại ngay.
  ```bash
  docker exec -it shared-redis sh -c 'REDISCLI_AUTH=$REDIS_PASSWORD redis-cli DEL postpilot:hold:platform:<NỀN TẢNG>'   # một kênh: postpilot:hold:channel:<id kênh>
  docker exec -it shared-postgres psql -U fbposter -d fb_autoposter -c \
    "UPDATE posts SET next_retry_at = NOW() WHERE status = 'FAILED' AND last_error_code = 429 AND next_retry_at > NOW()
     AND channel_id IN (SELECT id FROM channels WHERE platform = '<NỀN TẢNG>');"   # một kênh: AND channel_id = '<id kênh>'
  ```
* Lý do là "workspace đã dùng hết lượt đăng…": xoá thêm khoá `postpilot:share:<NỀN TẢNG>:<kỳ>:<id workspace>`, tìm bằng `--scan --pattern "postpilot:share:*"` như trên. Workspace được tính lại từ đầu cho cả kỳ, nên chỉ làm khi nền tảng đã tăng hạn mức.

## Worker không đọc được tệp đã tải lên

Xem dòng log `uploaded files are read from the object storage` của worker: nhà cung cấp, host và bucket phải giống API.

| Lý do, ở mọi kênh | Nghĩa là | Các bài |
| --- | --- | --- |
| không tìm thấy tệp của bài trong PostPilot | Worker đọc kho khác với API | Hỏng ngay lần đầu; sửa xong bấm *Thử lại ngay* từng bài |
| chưa đọc được tệp của bài | Không kết nối được kho, kho từ chối khoá, hoặc ngừng gửi giữa chừng | Tự thử lại, tối đa 3 lần |
| PostPilot chưa cấu hình nơi lưu tệp | Worker thiếu biến môi trường của kho | Hỏng ngay lần đầu; sửa xong bấm *Thử lại ngay* từng bài |

## Triển khai & rollback migration 000016 và 000017

**Triển khai**: chạy `migrate`, dừng worker cũ, rồi khởi động `api` và worker mới. Không chạy hai phiên bản worker cùng lúc: bản cũ không kiểm tra `publish_run`. Mỗi migration chờ khoá tối đa 5 giây; nếu bảng `posts` đang bận nó dừng mà không đổi gì, chạy lại là được. Cả hai chỉ thêm cột có giá trị mặc định và một index.

**Rollback** về bản trước 000016. Bản cũ không tự phục hồi bài kẹt và không biết bài nào có thể đã công khai, nên làm đủ các bước theo thứ tự:

1. Dừng `api` và mọi worker.
2. Kết thúc các bài đang đăng dở; bản cũ không bao giờ lấy lại chúng:
   ```sql
   UPDATE posts SET status = 'FAILED', next_retry_at = NULL, outcome_unknown = TRUE, publish_run = gen_random_uuid()::text,
          last_error_message = 'outcome unknown: the run was interrupted'
   WHERE status = 'PROCESSING';
   ```
3. Kiểm tra trên kênh các bài có thể đã công khai. Bản cũ cho sửa và đăng lại chúng mà không hỏi, nên bài **đã** có trên kênh thì chuyển `CANCELLED`:
   ```sql
   SELECT id, channel_id, status, last_error_message FROM posts
   WHERE (outcome_unknown OR encrypted_publish_handle <> '') AND status NOT IN ('PUBLISHED', 'CANCELLED');
   ```
4. Xoá các hàng đợi Redis: `DEL postpilot:queue:fast postpilot:queue:heavy postpilot:queue:upload`. Bản cũ không đọc hàng đợi thứ ba.
5. Lùi schema **bằng image mới**, trước khi đổi `BACKEND_IMAGE`. Mỗi lần `migrate down` lùi một migration, số lớn nhất trước: lần đầu 000018, lần hai 000017, lần ba 000016; xem lại bằng `migrate status`. Image cũ không biết 000016 và 000017 nên sẽ lùi nhầm migration khác và mất dữ liệu.
   - 000018: mất các ticket upload đang mở. Bản cũ nào có migration này thì tạo lại bảng khi chạy `migrate`.
   - 000017: mọi bài còn lần đăng đang mở chuyển thành `FAILED`, chưa rõ kết quả, không tự thử lại.
   - 000016: mất thông tin bài nào có thể đã công khai.
   - Bỏ qua bước này cũng được khi không có bài nào ở `AWAITING_PLATFORM` hoặc còn publish handle (Facebook không tạo ra bài như vậy): bản cũ chạy được trên schema mới.
6. Trả các bài đang chờ về lịch; job của chúng đã bị xoá ở bước 4:
   ```sql
   UPDATE posts SET status = 'SCHEDULED' WHERE status = 'QUEUED';
   ```
7. Đổi sang image cũ và khởi động lại.

## Migration 000007 và bài soạn sẵn

Xem mục *Triển khai & rollback migration 000007* trong [DEPLOY_VPS.md](DEPLOY_VPS.md): thứ tự deploy, rollback image-only (kèm SQL đối soát) và cảnh báo `migrate down` xoá bảng `library_items` (luôn `pg_dump` trước).
