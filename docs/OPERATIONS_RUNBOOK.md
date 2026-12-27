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
| `AWAITING_PLATFORM`, video chờ trong hộp thư TikTok | 24 giờ | `FAILED`, cảnh báo "Chưa đăng trong app TikTok" |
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
| chưa đọc được tệp của bài | Không kết nối được kho, kho từ chối khoá, hoặc ngừng gửi giữa chừng. Log có `stored with a Content-Encoding`: tệp được tải lên kèm header đó, người duyệt có thể đã xem một video khác; tải tệp lên lại không kèm header | Tự thử lại, tối đa 3 lần |
| PostPilot chưa cấu hình nơi lưu tệp | Worker thiếu biến môi trường của kho | Hỏng ngay lần đầu; sửa xong bấm *Thử lại ngay* từng bài |

## YouTube

YouTube bật khi cả API và worker có `YOUTUBE_CLIENT_ID` và `YOUTUBE_CLIENT_SECRET`. Chỉ điền một trong hai biến, hoặc cấu hình sai, thì log của tiến trình đó có dòng `YouTube is left out`; các nền tảng khác vẫn chạy. Khi khởi động, mỗi tiến trình ghi các nền tảng nó đã bật vào dòng `registered publishing platforms`: hai tiến trình phải giống nhau.

| Biến | Tiến trình | Giá trị |
| --- | --- | --- |
| `YOUTUBE_CLIENT_ID`, `YOUTUBE_CLIENT_SECRET` | API, worker | Ứng dụng Google của PostPilot |
| `YOUTUBE_REDIRECT_URI` | API | `https://postpilot.hexta.org/api/v1/auth/youtube/callback`, giống hệt địa chỉ khai ở Google |
| `YOUTUBE_UPLOADS_PER_WORKSPACE` | API, worker | Số lượt tải lên mỗi workspace có trong một ngày, mặc định 20. Hai tiến trình phải dùng cùng một số |
| `YOUTUBE_MAX_VIDEO_MB` | worker | Tệp lớn nhất, mặc định 2048 |

Trên k3s, API và worker cùng đọc secret `postpilot-env`. Thêm biến: chạy `hexta/scripts/update-env.sh --seal postpilot <TÊN_BIẾN>...` trong repo `Hexta-infra`, merge nhánh `seal-secrets/...`, đợi Argo CD đồng bộ xong, rồi `kubectl -n postpilot rollout restart deployment api worker`.

### Đăng ký ứng dụng Google

1. Tạo một project trên Google Cloud chỉ dùng cho bản production. Bản chạy thử dùng project khác: quyền bị gỡ ở một bản sẽ mất ở mọi bản cùng project.
2. Bật *YouTube Data API v3*.
3. OAuth consent screen: loại *External*, scope `youtube.upload` và `youtube.readonly`, link tới trang Quyền riêng tư và Điều khoản. **Publish app** ("In production") trước khi kết nối kênh đầu tiên: ở "Testing" mọi kết nối hết hạn sau 7 ngày.
4. Tạo OAuth client loại *Web application* với redirect URI ở bảng trên.
5. Đợi đủ 7 ngày kể từ khi ba trang pháp lý và trang đăng nhập có điều khoản cho YouTube trên production, rồi mới làm bước 7. Từ bước 7, mọi workspace đều kết nối được kênh YouTube; một phiên đăng nhập dài 7 ngày, nên tới lúc đó ai cũng đã thấy câu đồng ý.
6. Nếu chưa từng bật TikTok: xoá các quyền đã cấp cho ứng dụng MCP, bằng lệnh bên dưới.
7. Điền biến môi trường rồi khởi động lại API và worker.

**Chưa làm bước 7 khi ai cũng tạo được tài khoản PostPilot.** Tên kênh và link video của mọi workspace đi vào một cuộc trò chuyện Telegram (`TELEGRAM_CHAT_ID`), mà [chính sách của Google](https://developers.google.com/terms/api-services-user-data-policy) chỉ cho người khác xem dữ liệu đó khi chủ kênh đồng ý. Có hai cách, code hiện chưa có cách nào: chặn người lạ tạo tài khoản, cả ở form lẫn khi đăng nhập bằng Facebook, và kiểm tra các tài khoản đã có; hoặc bỏ tên và link khỏi thông báo về YouTube.

Khi Google chưa xác minh ứng dụng, người kết nối thấy cảnh báo của Google và tối đa 100 người kết nối được, tính suốt đời project. Video vẫn đăng công khai được: từ 02/11/2026 YouTube [không còn khoá video](https://developers.google.com/youtube/v3/revision_history) của ứng dụng chưa qua kiểm tra.

Người từng cho một ứng dụng MCP truy cập là đồng ý khi PostPilot chỉ có Fanpage; quyền đó cũng dùng được cho kênh YouTube. Muốn mọi người đọc lại trang đồng ý và quyết định lại thì xoá các quyền đã cấp, một lần: sau khi bản này đã chạy và ngay trước khi điền biến môi trường của nền tảng đầu tiên. Ứng dụng MCP sẽ hỏi đăng nhập lại:

```bash
docker exec -it shared-postgres psql -U fbposter -d fb_autoposter -c 'DELETE FROM oauth_tokens;'
```

Lệnh này không đụng tới ứng dụng chạy `cmd/mcp`: nó đăng nhập bằng email và mật khẩu của một tài khoản PostPilot, và làm được mọi việc tài khoản đó làm được.

### Hạn mức

Cả project có 100 lượt tải lên mỗi ngày, tính cả lượt bị từ chối, và bắt đầu lại lúc 0 giờ Pacific (14 hoặc 15 giờ Việt Nam). Với 20 lượt mỗi workspace, năm workspace dùng hết. Xin thêm: [form của YouTube](https://support.google.com/youtube/contact/yt_api_form), YouTube sẽ kiểm tra ứng dụng theo [Developer Policies](https://developers.google.com/youtube/terms/developer-policies).

### Trước khi xin xác minh hoặc thêm hạn mức

[Google yêu cầu](https://support.google.com/cloud/answer/13464321):

* **Trang chủ** giới thiệu PostPilot, mở được khi chưa đăng nhập và có link tới trang Quyền riêng tư. Google không nhận trang chỉ để đăng nhập, mà `https://postpilot.hexta.org` hiện là như vậy.
* **Tên miền** `hexta.org` đã xác minh trong Google Search Console, bằng một tài khoản là Owner hoặc Editor của project.
* **Lý do** cần từng scope, và vì sao scope hẹp hơn không đủ.
* **Video minh hoạ**, để *Không công khai* trên YouTube: trang đồng ý của Google bằng tiếng Anh, thanh địa chỉ có client ID, rồi kết nối kênh và đăng một video.

Ba trang pháp lý và trang đăng nhập đã có những điều Developer Policies yêu cầu. Khi sửa các trang này, giữ đủ:

* **Trang đăng nhập**: người dùng đồng ý với Điều khoản và Quyền riêng tư trước khi dùng PostPilot.
* **Quyền riêng tư**: PostPilot dùng YouTube API Services; link tới [Chính sách quyền riêng tư của Google](http://www.google.com/policies/privacy); dữ liệu YouTube nào được lưu (mã và tên kênh, mã và trạng thái video, token đã mã hoá), để làm gì và đưa cho ai; trình duyệt lưu gì; cách gỡ quyền ở [trang bảo mật của Google](https://security.google.com/settings/security/permissions).
* **Điều khoản**: dùng PostPilot là đồng ý với [điều khoản của YouTube](https://www.youtube.com/t/terms).
* **Xoá dữ liệu**: xong trong 7 ngày kể từ khi người dùng yêu cầu. Cách làm ở mục *Yêu cầu xoá dữ liệu*.

Người dùng gỡ quyền ở phía Google thì kênh thành *Hết hạn* ở lượt kiểm tra token kế tiếp (mỗi 12 giờ). Không kết nối lại thì xoá kênh trong 30 ngày.

### PostPilot báo gì, làm gì

| Báo | Nghĩa là | Làm gì |
| --- | --- | --- |
| PostPilot chưa cấu hình YOUTUBE (trong studio: *no publisher adapter registered for platform YOUTUBE*) | Worker thiếu hai biến ở trên, còn API thì có | Điền biến cho worker, khởi động lại, rồi bấm *Thử lại ngay* từng bài |
| PostPilot đã dùng hết lượt tải lên YouTube hôm nay | Hết hạn mức ngày của cả project | Không cần làm gì, bài tự đăng sau 0 giờ Pacific. Hay gặp thì xin thêm hạn mức |
| workspace đã dùng hết lượt đăng YouTube hôm nay | Hết phần của workspace | Như trên, hoặc tăng `YOUTUBE_UPLOADS_PER_WORKSPACE` |
| kênh đã đạt giới hạn tải lên của YouTube | Giới hạn riêng của kênh | PostPilot thử lại sau 4 giờ. Kênh mới nên xác minh số điện thoại với YouTube |
| ứng dụng Google của PostPilot chưa bật YouTube Data API | Thiếu bước 2 ở trên | Bật API, rồi bấm *Thử lại ngay* từng bài |
| Kênh thiếu quyền, cần kết nối lại YouTube | Người kết nối bỏ chọn một quyền | Kết nối lại, giữ mọi quyền |
| tài khoản đang dùng một Kênh khác, cần kết nối lại YouTube | Tài khoản Google đã chuyển sang kênh khác | Kết nối lại, chọn đúng kênh |
| YouTube chưa nhận đủ video | *Kiểm tra lại* gặp một lần tải lên dở dang; nó chỉ hỏi, không gửi nốt | *Đăng lại*: PostPilot gửi nốt phần còn thiếu, hoặc tải lại từ đầu nếu YouTube đã bỏ lần đó |
| Mọi kênh hết hạn sau 7 ngày | Consent screen còn ở "Testing" | *Publish app*, rồi kết nối lại |
| *Đã đăng*, YouTube đang để video ở chế độ Riêng tư | YouTube hoặc cài đặt của kênh giữ video ở chế độ khác với chế độ đã chọn | Xem lý do và đổi chế độ hiển thị trong YouTube Studio |

### Kiểm tra với kênh thật

Làm một lần sau khi bật, với một kênh thử:

1. Kết nối kênh.
2. Đăng một video Riêng tư, chờ *Đã đăng*.
3. Đăng một video *Ai có link*, xem YouTube có giữ chế độ đó không.
4. Đăng một video dọc 20 giây, xem YouTube có xếp vào Shorts không.
5. Đăng một tệp trên 100 MB.
6. *Đăng ngay* từ studio.
7. Đặt kênh mặc định khác cho tài khoản Google, bấm kiểm tra token: kênh phải thành *Hết hạn*.
8. Ít nhất một ngày sau khi kết nối, xoá kênh trong PostPilot: PostPilot phải biến mất khỏi [trang bảo mật của Google](https://security.google.com/settings/security/permissions), và kênh thứ hai của cùng tài khoản vẫn phải đăng được.
9. Kết nối lại chính tài khoản vừa xoá ngay sau đó; một giờ sau bấm *Kiểm tra*: kênh phải còn dùng được.
10. Tải một video nhỏ lên bằng `upload_url` của `POST /api/v1/media/presign`, thêm header `Content-Encoding: gzip`, rồi đăng một bài dùng tệp đó: bài phải dừng với *chưa đọc được tệp của bài*, và log của worker có `stored with a Content-Encoding`. Nếu bài vẫn được gửi đi thì kho không báo header này, và PostPilot chưa chặn được những tệp như vậy.

## TikTok

TikTok bật khi cả API và worker có `TIKTOK_CLIENT_KEY` và `TIKTOK_CLIENT_SECRET`. Chỉ điền một trong hai biến, hoặc cấu hình sai, thì log của tiến trình đó có dòng `TikTok is left out`; các nền tảng khác vẫn chạy. Hai tiến trình phải ghi cùng các nền tảng ở dòng `registered publishing platforms`.

| Biến | Tiến trình | Giá trị |
| --- | --- | --- |
| `TIKTOK_CLIENT_KEY`, `TIKTOK_CLIENT_SECRET` | API, worker | Ứng dụng TikTok của PostPilot |
| `TIKTOK_REDIRECT_URI` | API | `https://postpilot.hexta.org/api/v1/auth/tiktok/callback`, giống hệt địa chỉ khai ở TikTok |

PostPilot gửi video vào **hộp thư TikTok** của tài khoản. Người giữ điện thoại mở thông báo trong app TikTok, viết nội dung rồi đăng. Khi video tới nơi, Telegram báo *Đã gửi vào hộp thư TikTok*; đăng xong thì bài trong PostPilot thành *Đã đăng*. Nội dung viết trong PostPilot không sang TikTok.

### Đăng ký ứng dụng TikTok

TikTok phải duyệt ứng dụng thì mọi người mới dùng được. [Tiêu chí duyệt](https://developers.tiktok.com/docs/en/app-review-guidelines): không nhận ứng dụng dùng riêng hay còn đang thử, và trang web khai báo không được là trang đăng nhập hay landing page. Trước khi được duyệt, dùng [Sandbox](https://developers.tiktok.com/docs/en/add-a-sandbox) với tối đa 10 tài khoản TikTok đã thêm vào. TikTok chỉ ghi Sandbox không đăng được video công khai; gửi vào hộp thư thì phải thử mới biết.

1. Tạo ứng dụng ở [TikTok for Developers](https://developers.tiktok.com/), thêm sản phẩm *Login Kit* và *Content Posting API*.
2. Xin hai scope `user.info.basic` và `video.upload`.
3. Khai redirect URI ở bảng trên: phải là `https`, không có tham số.
4. Xác minh tên miền của `R2_PUBLIC_BASE_URL`, vì TikTok tự tải video từ đó. Phải là tên miền riêng, không dùng được `r2.dev`, và không được chuyển hướng. Xác minh `hexta.org` bằng DNS thì mọi tên miền con cũng được tính, kể cả trang web và các trang pháp lý mà TikTok cũng đòi xác minh. Cache trước tên miền này phải phân biệt tham số của địa chỉ (`x-start`, `x-visit`), như mặc định của Cloudflare; nếu không, người duyệt và TikTok có thể nhận bản cũ của một tệp đã tải lên lại.
5. Đợi đủ 7 ngày như với YouTube. Ba trang pháp lý đã nói về TikTok; khi sửa thì giữ đủ: dữ liệu TikTok nào được lưu và để làm gì, cách gỡ quyền trong app TikTok, và video chờ trong hộp thư cho tới khi chủ tài khoản tự đăng.
6. Nếu chưa từng bật YouTube: xoá các quyền đã cấp cho ứng dụng MCP, bằng lệnh ở phần YouTube.
7. Tạo Sandbox, thêm các tài khoản thử. Điền key hiện ở trang Sandbox vào biến môi trường rồi khởi động lại API và worker.
8. Quay video minh hoạ trên đúng tên miền đã khai: kết nối tài khoản, gửi một video, mở nó trong hộp thư TikTok. Tối đa 5 video, mỗi video 50 MB. Gửi ứng dụng đi duyệt.
9. Được duyệt thì chuyển sang key của bản production:
   * Gỡ lịch các bài TikTok đang chờ: nội dung về bản nháp. Xoá một tài khoản là xoá cả bài của nó.
   * Xoá các tài khoản đã kết nối. TikTok cấp mã tài khoản riêng cho từng ứng dụng, nên với key mới PostPilot có thể coi tài khoản cũ là tài khoản khác và không gỡ được quyền cũ.
   * Đổi key, khởi động lại API và worker, kết nối lại, rồi lên lịch lại từ bản nháp.

### PostPilot báo gì, làm gì

| Báo | Nghĩa là | Làm gì |
| --- | --- | --- |
| PostPilot chưa cấu hình TIKTOK (trong studio: *no publisher adapter registered for platform TIKTOK*) | Worker thiếu hai biến ở trên, còn API thì có | Điền biến cho worker, khởi động lại, rồi bấm *Thử lại ngay* từng bài |
| Chưa đăng trong app TikTok | Sau 24 giờ video vẫn nằm trong hộp thư | Mở thông báo trong app TikTok để đăng rồi bấm *Kiểm tra lại*, hoặc huỷ bài |
| Tệp bị thay sau khi duyệt, xem lại video trước khi đăng (hoặc *đã đăng*) | Có người ghi lại tệp sau khi duyệt; PostPilot không biết TikTok đã lấy tệp nào | Người duyệt xem video ngay trong app TikTok; không đúng video đã duyệt thì xoá trong app, rồi tạo bài mới với tệp tải lên lại. Đừng so với bài trong PostPilot: ở đó đã là tệp mới |
| đã có 5 video chờ đăng trong app TikTok | TikTok nhận tối đa 5 video chưa đăng trong 24 giờ | Đăng bớt trong app; PostPilot tự thử lại |
| TikTok chưa xác minh tên miền chứa video của PostPilot | Thiếu bước 4 ở trên, hoặc vừa đổi `R2_PUBLIC_BASE_URL` | Xác minh tên miền, rồi bấm *Thử lại ngay* từng bài |
| TikTok không tải được video từ PostPilot | TikTok không mở được địa chỉ của tệp | Mở thử địa chỉ từ ngoài mạng; phải trả tệp ngay, không chuyển hướng. PostPilot tự thử lại, tối đa 3 lần |
| Tài khoản thiếu quyền, cần kết nối lại TikTok | Người kết nối tắt một quyền | Kết nối lại, giữ mọi quyền |
| TikTok đang cấm tài khoản đăng bài | TikTok phạt tài khoản | Xem thông báo trong app TikTok |
| đã huỷ trong app TikTok | Người giữ điện thoại xoá video khỏi hộp thư | Bấm *Thử lại ngay* nếu muốn gửi lại |

Huỷ hay xoá một bài đang chờ trong PostPilot không lấy lại video đã nằm trong hộp thư TikTok, và từ đó không có tin nhắn nào nữa, kể cả khi tệp đã bị thay. Đừng đăng video đó, xoá nó trong app.

### Kiểm tra với tài khoản thật

Làm một lần sau khi bật, với một tài khoản thử:

1. Kết nối tài khoản.
2. Gửi một video: video có trong hộp thư TikTok, Telegram có tin báo.
3. Đăng video đó trong app, chờ PostPilot hiện *Đã đăng*.
4. Gửi một video khác rồi huỷ bài trong PostPilot: trạng thái là *Đã hủy* và không có thêm tin nào.
5. Gửi sáu video trong một ngày mà không đăng: bài thứ sáu phải *Tạm hoãn* với lý do *đã có 5 video chờ đăng*.
6. Để qua 2 giờ rồi gửi thêm một video: token cũ đã hết hạn, bài vẫn phải đi.
7. Kết nối lại, rồi gỡ quyền của PostPilot trong app TikTok: ở lượt kiểm tra token kế tiếp (mỗi 12 giờ), tài khoản phải thành *Hết hạn*. Phần "Yêu cầu xoá dữ liệu" dựa vào điều này.
8. Kết nối lại, rồi xoá tài khoản trong PostPilot: PostPilot phải biến mất khỏi danh sách ứng dụng được cấp quyền trong app TikTok.
9. Nếu chưa làm với YouTube: bước 10 ở phần YouTube, với một bài TikTok.

## Yêu cầu xoá dữ liệu

Các trang pháp lý hứa: dữ liệu YouTube được xoá trong 7 ngày kể từ khi có người yêu cầu, và trong 30 ngày kể từ khi chủ kênh gỡ quyền ở phía Google mà không kết nối lại. PostPilot không tự làm việc này. Mỗi tuần, tìm các kênh đã mất quyền và email chủ workspace:

```sql
SELECT c.id, o.name AS workspace, c.updated_at, string_agg(u.email, ', ') AS owners
FROM channels c JOIN organizations o ON o.id = c.organization_id
LEFT JOIN organization_members m ON m.organization_id = o.id AND m.org_role = 'OWNER' LEFT JOIN users u ON u.id = m.user_id
WHERE c.platform = 'YOUTUBE' AND c.token_status = 'EXPIRED' GROUP BY c.id, o.name ORDER BY c.updated_at;
```

`updated_at` là lúc kênh mất quyền. Nhắc họ trước khi xoá, vì bài và lịch sử đăng mất theo kênh. Câu này không lấy tên kênh vì đó là dữ liệu từ YouTube; chủ workspace thấy kênh nào hết hạn trong mục Kênh.

### Trước khi làm

Mỗi yêu cầu một phiên `psql` mới. Làm trọn mục *Một kênh* trong phiên đó, vì bước sau dùng lại kết quả của bước trước; phải chờ ai thì hôm sau nhập lại các giá trị rồi làm tiếp.

```bash
docker exec -it shared-postgres psql -U fbposter -d fb_autoposter
```

* Tên kênh, email và địa chỉ tệp do người lạ viết, và có thể chứa cả một câu lệnh SQL. Đừng viết chúng vào câu SQL. Nhập bằng `\prompt`, từng lệnh một; psql tự thêm dấu nháy ở chỗ `:'...'`. Giá trị lấy từ thư thì gõ tay, đừng dán: `\prompt` chỉ nhận dòng đầu, các dòng sau chạy như lệnh.
* Trước mỗi `DELETE` hay `UPDATE`, gõ `BEGIN;`. Số dòng đúng như mong đợi thì `COMMIT;`, không thì `ROLLBACK;`.

### Kiểm tra người yêu cầu

Ai cũng giả được địa chỉ người gửi của một email. Chưa có bằng chứng dưới đây thì đừng xoá gì.

* Trả lời rằng đã nhận, và khi nào xong.
* Gửi một mã ngẫu nhiên trong một thư mới, đến địa chỉ lấy từ database, và nói rõ sẽ xoá gì. Đừng bấm *Trả lời*: thư có thể đi đến một địa chỉ khác (`Reply-To`). Chỉ xoá khi thư trả lời có đúng mã.
* Xong thì báo kết quả qua email. Bản sao lưu, tin nhắn Telegram, log của `api` và `worker` còn tên kênh hay tên người đó thì xoá, hoặc nói sẽ giữ đến khi nào. Log mất khi pod được thay, lúc không có bài nào đang đăng: `kubectl -n postpilot rollout restart deployment/api deployment/worker`.

**Xoá kênh.** Tìm kênh theo mã, hoặc theo một phần của tên. Kênh YouTube chỉ tìm được theo mã ([chỗ xem mã](https://support.google.com/youtube/answer/3250431)):

```sql
\prompt 'Mã hoặc tên kênh: ' tim
```
```sql
SELECT c.id, o.name AS workspace, c.platform, c.external_id, c.name, c.token_status, c.updated_at, c.refresh_token_expires_at, m.org_role, u.email
FROM channels c JOIN organizations o ON o.id = c.organization_id
LEFT JOIN organization_members m ON m.organization_id = o.id AND m.org_role IN ('OWNER', 'ADMIN') LEFT JOIN users u ON u.id = m.user_id
WHERE :'tim' <> '' AND (c.external_id = :'tim' OR (c.platform <> 'YOUTUBE' AND position(lower(:'tim') IN lower(c.name)) > 0)) ORDER BY c.id;
```

Nhiều kênh có thể trùng tên. Chỉ gửi mã cho kênh mà người yêu cầu nói tới; chưa rõ là kênh nào thì hỏi lại, và đừng kể các dòng tìm được. Mỗi kênh một mã riêng, trong một thư riêng.

Không có dòng nào thì gõ lại mã, vì chữ hoa và chữ thường khác nhau. Chỉ coi là kênh đã được xoá khi OWNER xác nhận mục Kênh không còn kênh đó; khi ấy làm mục *Phần còn lại của workspace*.

Người yêu cầu không ở trong workspace, workspace không trả lời, hoặc dòng đó không có địa chỉ nào, thì họ phải chứng minh mình quản lý đúng kênh ở dòng đó:

* YouTube, Facebook: họ ghi một từ bạn chọn vào phần mô tả của kênh. Mở kênh bằng `external_id` ở dòng đó (`youtube.com/channel/<mã>`, `facebook.com/<mã>`), đừng mở bằng link họ gửi.
* TikTok: PostPilot chỉ biết tên hiển thị. Nhờ họ gỡ quyền của PostPilot trong app TikTok, rồi hai ngày sau chạy lại câu trên. Chỉ xoá khi `token_status` ở dòng đó đã đổi từ `ACTIVE` sang `EXPIRED`, `updated_at` nằm trong hai ngày đó, và `refresh_token_expires_at` chưa tới (tới hạn thì kênh tự mất quyền). Đừng dựa vào tin Telegram, vì tin chỉ có tên kênh.
* TikTok, kênh đã `EXPIRED` từ trước: hỏi họ gỡ quyền ngày nào. Chỉ xoá khi ngày đó khớp `updated_at`, và workspace đã được báo mà không phản đối trong 7 ngày.

**Xoá tài khoản PostPilot.** Gửi mã đến chính địa chỉ của tài khoản đó.

Họ không đọc được hộp thư đó nữa thì nhờ họ đăng nhập và tạo một workspace có tên `xoa-tai-khoan-<mã ngẫu nhiên>` (*Tạo workspace mới*), rồi tìm người đã tạo nó:

```sql
\prompt 'Tên workspace: ' ma
```
```sql
SELECT u.email, u.full_name FROM organizations o JOIN organization_members m ON m.organization_id = o.id AND m.created_at = o.created_at
JOIN users u ON u.id = m.user_id WHERE lower(o.name) = lower(:'ma');
```

Phải có đúng một dòng, và đúng là địa chỉ họ đã nêu. Đừng tìm theo OWNER, vì OWNER không nhất thiết là người đã tạo workspace. Báo cho địa chỉ đó, và chỉ xoá khi sau 5 ngày không có ai phản đối. Trong lúc chờ thì đừng làm gì khác theo yêu cầu đó, kể cả chuyển quyền OWNER.

Địa chỉ họ nêu không có trong `users` thì hỏi lại: người chỉ kết nối kênh bằng Facebook vẫn có tài khoản với địa chỉ lúc đăng ký. Tài khoản tạo bằng cách đăng nhập với Facebook thì có thể mang địa chỉ `fb_<mã>@facebook.invalid`, nhưng trang đăng nhập không có nút đó, nên câu này thường ra 0. Khác 0 thì hỏi người phát triển trước khi làm tiếp:

```sql
SELECT count(*) FROM users WHERE email LIKE '%@facebook.invalid';
```

### Một kênh

```sql
\prompt 'Cột id của kênh: ' kenh
```

1. Ghi lại workspace và các tệp của kênh, gồm cả ảnh trong bình luận. Xoá kênh xong thì không còn gì cho biết tệp nào của kênh, nên chép lại kết quả phòng khi mất phiên. Tệp đã bị thay khi sửa bài thì chỉ còn tìm được theo workspace.
   ```sql
   DROP TABLE IF EXISTS pg_temp.tep;
   CREATE TEMP TABLE tep AS SELECT a.id, a.storage_key, a.public_url FROM media_assets a
   WHERE a.organization_id = (SELECT organization_id FROM channels WHERE id = :'kenh') AND (
     EXISTS (SELECT 1 FROM posts p WHERE p.channel_id = :'kenh' AND p.media_urls ? a.public_url)
     OR EXISTS (SELECT 1 FROM posts p JOIN post_comments c ON c.post_id = p.id JOIN comment_attachments t ON t.comment_id = c.id
       WHERE p.channel_id = :'kenh' AND t.media_asset_id = a.id));
   TABLE tep;
   SELECT (SELECT organization_id FROM channels WHERE id::text = :'kenh') AS workspace \gset
   ```
2. Bạn không ở trong workspace của kênh thì tạm thêm mình vào:
   ```sql
   \prompt 'Email của bạn: ' toi
   ```
   ```sql
   INSERT INTO organization_members (organization_id, user_id, org_role)
   SELECT :'workspace'::uuid, id, 'ADMIN' FROM users WHERE email = lower(:'toi');
   ```
3. Xoá kênh trong studio. Đừng dùng `DELETE FROM channels`: quyền ở nền tảng không được gỡ, và mã, tên tài khoản vẫn còn trong `channel_connections`.
   Người yêu cầu muốn xoá cả ghi chú khi duyệt bài thì chạy câu này trước khi xoá kênh, vì sau đó không tìm được nữa:
   ```sql
   DELETE FROM audit_logs WHERE action LIKE 'POST_REVIEW_%' AND entity_id IN (SELECT id::text FROM posts WHERE channel_id = :'kenh');
   ```
   Xoá kênh lúc còn bài đang đăng thì nhật ký ghi lại tên kênh, nên xoá dòng đó:
   ```sql
   DELETE FROM audit_logs WHERE action = 'CHANNEL_DELETE' AND entity_id = :'kenh';
   ```
4. Rút khỏi workspace, nếu đã thêm mình ở bước 2:
   ```sql
   DELETE FROM organization_members WHERE organization_id = :'workspace' AND user_id = (SELECT id FROM users WHERE email = lower(:'toi'));
   ```
5. Bỏ khỏi danh sách những tệp mà bài hay bản nháp khác còn dùng:
   ```sql
   DELETE FROM tep t WHERE EXISTS (SELECT 1 FROM posts WHERE media_urls ? t.public_url)
     OR EXISTS (SELECT 1 FROM library_items WHERE media_urls ? t.public_url)
     OR EXISTS (SELECT 1 FROM comment_attachments WHERE media_asset_id = t.id);
   TABLE tep;
   ```
   Xoá các tệp còn lại trong kho R2 và trong cache của Cloudflare, rồi trong database:
   ```sql
   DELETE FROM media_assets WHERE id IN (SELECT id FROM tep);
   ```
6. Tìm tài khoản còn lại mà không có kênh nào. Dòng nào của người yêu cầu thì xoá theo `id`:
   ```sql
   SELECT id, platform, account_id, account_name FROM channel_connections c
   WHERE organization_id = :'workspace' AND NOT EXISTS (SELECT 1 FROM channels WHERE connection_id = c.id);
   ```

### Phần còn lại của workspace

Xoá kênh không đụng đến bản nháp, tên và kế hoạch của các lô bài, nhật ký thao tác và những tệp khác. Đó là của cả workspace, nên chỉ xoá khi OWNER muốn và đã trả lời đúng mã. Còn OWNER khác thì báo cho cả họ, và chỉ xoá khi sau 5 ngày không có ai phản đối. Người đã tự xoá kênh trong studio rồi mới viết thư thì cũng làm mục này.

1. OWNER tự xoá bản nháp trong Kho nội dung, ở cả hai thẻ. Tìm workspace theo địa chỉ của OWNER (bước 1 của *Một tài khoản PostPilot*), rồi nhập id của nó:
   ```sql
   \prompt 'Id workspace: ' workspace
   ```
2. Lấy các tệp tải lên trước lúc nhận thư, rồi làm ngay bước 5 và 6 của *Một kênh*. Đừng để cách ra, vì tệp chưa dùng có thể vào một bài mới bất cứ lúc nào. Tệp tải lên sau đó thì ở lại, nên ghi rõ trong thư có mã.
   ```sql
   \prompt 'Lúc nhận thư (năm-tháng-ngày giờ:phút+07): ' ngay
   ```
   ```sql
   DROP TABLE IF EXISTS pg_temp.tep;
   CREATE TEMP TABLE tep AS SELECT id, storage_key, public_url FROM media_assets WHERE organization_id = :'workspace' AND created_at < :'ngay';
   ```
3. Xoá các lô không còn bài nào, và nhật ký:
   ```sql
   DELETE FROM post_batches b WHERE organization_id = :'workspace' AND NOT EXISTS (SELECT 1 FROM posts WHERE batch_id = b.id);
   DELETE FROM audit_logs WHERE organization_id = :'workspace';
   ```

### Một tài khoản PostPilot

Đừng chỉ xoá dòng trong `users`: workspace của người đó vẫn còn, không ai vào được nữa mà worker vẫn đăng bài của nó.

```sql
\prompt 'Email của tài khoản: ' email
```

1. Tìm các workspace mà người đó ở trong, hoặc đã rời đi nhưng còn kênh họ kết nối (`org_role` trống):
   ```sql
   SELECT o.id, o.name, m.org_role, (SELECT COUNT(*) FROM organization_members WHERE organization_id = o.id) AS members,
     (SELECT string_agg(x.email, ', ') FROM organization_members y JOIN users x ON x.id = y.user_id WHERE y.organization_id = o.id AND y.org_role = 'OWNER') AS owners
   FROM users u CROSS JOIN organizations o LEFT JOIN organization_members m ON m.organization_id = o.id AND m.user_id = u.id
   WHERE u.email = lower(:'email') AND (m.id IS NOT NULL
     OR EXISTS (SELECT 1 FROM channel_connections WHERE organization_id = o.id AND connected_by_user_id = u.id::text));
   ```
2. Workspace còn người khác thì giữ lại. Với từng workspace đó:
   ```sql
   \prompt 'Id workspace còn người khác: ' chung
   ```
   * Người đó là OWNER duy nhất thì chuyển quyền trước, cho thành viên mà họ chọn:
     ```sql
     \prompt 'Email người nhận quyền: ' nguoinhan
     ```
     ```sql
     UPDATE organization_members SET org_role = 'OWNER' WHERE organization_id = :'chung'
       AND user_id = (SELECT id FROM users WHERE email = lower(:'nguoinhan'));
     ```
   * Tên workspace có tên người đó thì đổi:
     ```sql
     \prompt 'Tên mới: ' tenmoi
     ```
     ```sql
     UPDATE organizations SET name = NULLIF(:'tenmoi', ''), slug = 'workspace-' || id::text WHERE id = :'chung';
     ```
   * Kênh mà người đó đã kết nối vẫn đăng bằng quyền của họ:
     ```sql
     SELECT c.id AS kenh, c.platform, c.name, a.account_name FROM channel_connections a JOIN channels c ON c.connection_id = a.id
     WHERE a.organization_id = :'chung' AND a.connected_by_user_id = (SELECT id::text FROM users WHERE email = lower(:'email'));
     ```
     Nhờ OWNER cho người khác kết nối lại những kênh đó trong *Thêm kênh*, nhưng không dùng *Nhập Page thủ công*, vì PostPilot sẽ vẫn ghi tên người cũ. OWNER nói đã kết nối lại mà kênh vẫn còn trong danh sách thì nhờ họ đăng nhập lại lần nữa. Đến ngày thứ 7 kể từ yêu cầu, kênh YouTube nào còn trong danh sách thì xoá, như ở trên. Kênh Facebook và TikTok thì giữ, vì xoá kênh là mất bài và lịch đăng của cả nhóm; riêng tài khoản TikTok của chính họ thì hỏi họ có muốn xoá không; muốn thì vẫn cần mã hoặc bằng chứng như ở *Xoá kênh*, trước khi chạy câu dưới đây.
     Rồi bỏ quyền và tên của người đó, kể cả khi danh sách đã trống. Từ lúc này cho đến khi có người kết nối lại kênh, bài đến giờ sẽ lỗi. Bài đã lỗi thì không tự đăng lại.
     ```sql
     UPDATE channels SET token_status = 'EXPIRED', encrypted_access_token = '', encrypted_refresh_token = '', updated_at = NOW()
     WHERE connection_id IN (SELECT id FROM channel_connections WHERE organization_id = :'chung'
       AND connected_by_user_id = (SELECT id::text FROM users WHERE email = lower(:'email')));
     DELETE FROM channel_connections WHERE organization_id = :'chung' AND connected_by_user_id = (SELECT id::text FROM users WHERE email = lower(:'email'));
     ```
3. Page nhập thủ công, hoặc kết nối từ trước migration 000008 (khoảng 09/12/2026), thì database không ghi đúng ai đã kết nối. Trong cùng thư của bước 2, hỏi người đó và các OWNER: người đó đã kết nối hay nhập token cho Page nào, kể cả ở workspace đã rời đi? Câu này liệt kê các Page còn quyền mà không ghi của ai, ở những workspace mà người đó còn ở trong, để hỏi từng OWNER về Page của họ:
   ```sql
   SELECT o.name AS workspace, c.id AS kenh, c.external_id, c.name FROM organization_members m JOIN organizations o ON o.id = m.organization_id
   JOIN channels c ON c.organization_id = o.id AND c.platform = 'FACEBOOK' AND c.connection_id IS NULL AND c.encrypted_access_token <> ''
   WHERE m.user_id = (SELECT id FROM users WHERE email = lower(:'email')) ORDER BY o.name;
   ```
   Page khác thì tìm như ở *Xoá kênh*. Ai cũng có thể kể tên Page của người khác, nên chỉ bỏ quyền khi OWNER của workspace có Page đó trả lời đúng mã, và chưa ai kết nối lại. Thư có mã hỏi đã có ai kết nối lại chưa, và nói rõ là bài của Page sẽ lỗi cho đến khi có người kết nối lại:
   ```sql
   \prompt 'Cột id của Page: ' kenh
   ```
   ```sql
   UPDATE channels SET token_status = 'EXPIRED', encrypted_access_token = '', updated_at = NOW() WHERE id = :'kenh' AND platform = 'FACEBOOK';
   ```
   Nhờ người đó tự gỡ trong Facebook ứng dụng Meta đã dùng để tạo token nữa; tên của nó có thể khác PostPilot. Với Page mà không ai nhớ, hoặc OWNER không trả lời, thì đó là cách duy nhất, nên nói rõ trong thư báo kết quả.
4. Workspace chỉ có người đó thì xoá. Tìm chúng, kèm các kênh và các tệp:
   ```sql
   DROP TABLE IF EXISTS pg_temp.rieng;
   CREATE TEMP TABLE rieng AS SELECT organization_id AS id FROM organization_members GROUP BY organization_id
     HAVING COUNT(*) = 1 AND bool_and(user_id = (SELECT id FROM users WHERE email = lower(:'email')));
   SELECT r.id AS workspace, c.id AS kenh, c.platform, c.name FROM rieng r LEFT JOIN channels c ON c.organization_id = r.id;
   SELECT storage_key, public_url FROM media_assets WHERE organization_id IN (SELECT id FROM rieng);
   ```
   Xoá từng kênh như ở trên, để quyền ở nền tảng được gỡ. Rồi xoá các tệp đó trong kho và trong cache. Workspace xoá sau cùng, vì danh sách tệp mất theo nó:
   ```sql
   DELETE FROM library_items WHERE organization_id IN (SELECT id FROM rieng);
   DELETE FROM organizations WHERE id IN (SELECT id FROM rieng);
   ```
5. Xoá tài khoản. Câu cuối phải báo `DELETE 1`. Báo `DELETE 0` là gõ sai địa chỉ, còn một workspace chưa có OWNER khác, hoặc còn dòng của họ trong `channel_connections`: làm lại từ bước 1.
   ```sql
   DELETE FROM organization_invitations WHERE email = lower(:'email');
   DELETE FROM users u WHERE email = lower(:'email')
     AND NOT EXISTS (SELECT 1 FROM channel_connections WHERE connected_by_user_id = u.id::text)
     AND NOT EXISTS (SELECT 1 FROM organization_members m WHERE m.user_id = u.id AND NOT EXISTS (
       SELECT 1 FROM organization_members WHERE organization_id = m.organization_id AND user_id <> u.id AND org_role = 'OWNER'));
   ```

## Triển khai & rollback các migration 000015 đến 000017, 000019 và 000020

Các migration này chỉ thêm cột có giá trị mặc định và một index, không đọc và không đổi dữ liệu có sẵn. Từ 000016, mỗi migration chờ khoá tối đa 5 giây; bảng đang bận thì nó dừng mà không đổi gì, chạy lại là được.

**Triển khai**: chạy `migrate`, dừng worker cũ, rồi khởi động `api` và worker mới. Không chạy hai phiên bản worker cùng lúc: bản cũ không kiểm tra `publish_run`.

Trên k3s, merge vào `main` là triển khai luôn: CI build image, `Hexta-infra` đổi tag, Argo CD chạy job `migrate` rồi thay API và worker (worker dùng `Recreate`, nên hai bản không chạy cùng lúc). Job `migrate` hỏng thì bản cũ vẫn chạy; Argo CD thử lại vài lần rồi dừng, khi đó bấm *Sync*.

Chọn lúc vắng cho mỗi lần thay bản cũ bằng bản này: lần merge đầu, lần bấm *Sync* sau khi `migrate` hỏng, và lần lên lại sau khi rollback. Worker cũ bỏ ngang bài đang đăng khi bị dừng, và API cũ còn nhận yêu cầu cạnh worker mới cho tới khi API mới sẵn sàng. Ngay trước đó, câu này không được trả về bài nào:
```sql
SELECT id, status, scheduled_at, updated_at FROM posts
WHERE status IN ('QUEUED', 'PROCESSING') OR (status = 'SCHEDULED' AND scheduled_at < NOW() + INTERVAL '30 minutes')
   OR (status = 'FAILED' AND retry_count < max_retries AND next_retry_at < NOW() + INTERVAL '30 minutes');
```
Trừ những bài `QUEUED` hoặc `PROCESSING` đã kẹt từ trước (`updated_at` đã nhiều giờ). Bản mới kết thúc bài kẹt ở `PROCESSING` và báo qua Telegram. Bài kẹt ở `QUEUED` thì nó có thể **đăng**, cả khi giờ hẹn đã qua lâu. Bài nào không muốn đăng nữa thì huỷ trước.

Trong lúc triển khai đừng bấm đăng. Sau đó:

* Bài *Chưa rõ đã đăng hay chưa*: kiểm tra trên Page trước khi đăng lại.
* Bài vừa được đưa vào hàng đợi mà trạng thái không đổi: bấm lại.

**Rollback** chỉ đổi image và giữ nguyên schema: bản cũ chạy được khi có thêm các cột này. Đừng chạy `migrate down`: mất tuỳ chọn YouTube và TikTok của bài, thông tin bài nào có thể đã công khai và refresh token. Lệnh này lùi số lớn nhất mà image của nó biết, chứ không phải migration chạy sau cùng, nên nó xoá bảng `upload_tickets` (000018) mà bản cũ đang dùng: image mới ở lần thứ ba, image cũ ngay lần đầu. Bản cũ không tự phục hồi bài kẹt, không biết bài nào có thể đã công khai và không đăng được YouTube hay TikTok, nên làm đủ các bước theo thứ tự:

1. Gỡ lịch hoặc huỷ các bài YouTube và TikTok đang chờ. Bản cũ sẽ báo hỏng từng bài khi tới giờ:
   ```sql
   SELECT p.id, p.status, p.scheduled_at FROM posts p JOIN channels c ON c.id = p.channel_id
   WHERE c.platform IN ('YOUTUBE', 'TIKTOK') AND (p.status = 'AWAITING_PLATFORM' AND c.platform = 'TIKTOK' OR p.status IN ('SCHEDULED', 'QUEUED') OR (p.status = 'FAILED' AND p.next_retry_at IS NOT NULL));
   ```
2. Dừng `api` và mọi worker. Trên k3s, tắt auto-sync trước, nếu không Argo CD bật lại chúng ngay: bỏ `automated` trong `hexta/argocd/apps/postpilot.yaml` của `Hexta-infra`, push, đợi Argo CD hết báo auto-sync, rồi:
   ```bash
   kubectl -n postpilot scale deployment api worker --replicas=0
   kubectl -n postpilot wait --for=delete pod -l 'app.kubernetes.io/name in (api,worker)' --timeout=90s
   ```
   Lệnh thứ hai đợi các bài đang đăng dừng hẳn; báo không tìm thấy pod nào cũng là xong.
3. Kết thúc các lần đăng dở. Bản cũ hoặc không bao giờ lấy lại chúng, hoặc sẽ đăng lại từ đầu:
   ```sql
   UPDATE posts SET status = 'FAILED', next_retry_at = NULL, outcome_unknown = TRUE, publish_run = gen_random_uuid()::text,
          last_error_code = 0, last_error_message = 'outcome unknown: not confirmed (stopped for a rollback)'
   WHERE status IN ('PROCESSING', 'AWAITING_PLATFORM')
      OR (encrypted_publish_handle <> '' AND status NOT IN ('PUBLISHED', 'CANCELLED'));
   ```
4. Kiểm tra trên kênh các bài có thể đã công khai. Bản cũ cho sửa và đăng lại chúng mà không hỏi, nên bài **đã** có trên kênh thì chuyển `CANCELLED`:
   ```sql
   SELECT id, channel_id, status, last_error_message FROM posts
   WHERE (outcome_unknown OR encrypted_publish_handle <> '') AND status NOT IN ('PUBLISHED', 'CANCELLED');
   UPDATE posts SET status = 'CANCELLED', encrypted_publish_handle = '' WHERE id IN ('<id bài>');
   ```
5. Xoá các hàng đợi Redis. Bản cũ không đọc hàng đợi thứ ba:
   ```bash
   docker exec -it shared-redis sh -c 'REDISCLI_AUTH=$REDIS_PASSWORD redis-cli DEL postpilot:queue:fast postpilot:queue:heavy postpilot:queue:upload'
   ```
6. Trả các bài đang chờ về lịch; job của chúng đã bị xoá ở bước 5:
   ```sql
   UPDATE posts SET status = 'SCHEDULED' WHERE status = 'QUEUED';
   ```
7. Đổi sang image cũ và khởi động lại. Trên k3s: chạy workflow *Release* của `Hexta-infra` với app `postpilot` và tag cũ, rồi bật lại `automated`. Revert ở `main` của PostPilot trước lần merge kế tiếp, vì lần đó sẽ đưa bản mới trở lại.

Bản cũ xoá kênh YouTube hay TikTok mà không gỡ quyền ở nền tảng, nên đợi bản mới rồi hãy xoá, hoặc nhắc chủ tài khoản tự gỡ.

## Migration 000007 và bài soạn sẵn

Xem mục *Triển khai & rollback migration 000007* trong [DEPLOY_VPS.md](DEPLOY_VPS.md): thứ tự deploy, rollback image-only (kèm SQL đối soát) và cảnh báo `migrate down` xoá bảng `library_items` (luôn `pg_dump` trước).
