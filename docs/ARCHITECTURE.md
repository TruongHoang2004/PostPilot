# 🏗 Kiến Trúc Tổng Thể Hệ Thống PostPilot (DDD, Hexagonal & Infrastructure Architecture)

Tài liệu này mô tả toàn diện kiến trúc **Domain-Driven Design (DDD)** và **Hexagonal Architecture (Ports & Adapters)** của dự án **PostPilot**, phân ranh giới các Bounded Contexts, mô hình dữ liệu (Database & Queue), vòng đời trạng thái bài đăng, và kiến trúc triển khai hạ tầng Production (2-Stack Docker Compose & CI/CD).

---

## 1. Cấu Trúc Thư Mục Toàn Dự Án (Repository Tree)

```text
PostPilot/
├── cmd/                                # 3 Binary Entrypoints của Golang Backend
│   ├── api/main.go                     # HTTP REST API Server (:8080) & Embedded UI
│   ├── worker/main.go                  # Background Cron Scheduler & Queue Worker
│   └── migrate/main.go                 # Database Schema Migration CLI (up/down/status)
├── internal/                           # Core Backend Packages (Zero external Go dependencies)
│   ├── domain/                         # CORE DOMAIN: Post & Publishing (Platform-agnostic)
│   │   ├── channel.go                  # Channel Entity, PlatformType, RateLimitUsage, TokenStatus
│   │   ├── media.go                    # MediaAsset, MediaAttachment, MediaType & QueueTier Routing
│   │   ├── post.go                     # Post Aggregate Root, PublishLog, PublishJobPayload & Invariants (CanEdit/ApplyPatch)
│   │   ├── schedule.go                 # SchedulePlan, GenerateScheduleSlots, Occupancy, PostQuery, PostBatch, PostPatch
│   │   ├── library.go                  # LibraryItem (bài soạn sẵn, xoá mềm bằng archived_at), LibraryQuery, LibraryPatch
│   │   ├── ports.go                    # Outbound Ports: PublisherPort, PublisherError, PublisherRegistry
│   │   ├── connector.go                # Outbound Port: ConnectorPort (kết nối tài khoản qua OAuth)
│   │   └── credentials.go              # Outbound Port: TokenRefresher (làm mới token hết hạn)
│   ├── app/publishing/                 # APPLICATION SERVICE: target resolution, RBAC/approval rules, bulk planning, dispatch
│   │   └── service.go                  # Service.Create / PlanBulk / CreateBulk / Update (dùng chung cho handler đơn & hàng loạt)
│   ├── app/credentials/                # APPLICATION SERVICE: token dùng được cho một kênh, làm mới trước khi hết hạn
│   │   └── service.go                  # Service.AccessToken / Renew / Verify / Close
│   ├── api/                            # PRIMARY ADAPTER: Modular HTTP Handlers by Bounded Context
│   │   ├── server.go                   # Router, Dependency Injection, Middleware (CORS, Logging, Recovery)
│   │   ├── publishing_handler.go       # Publishing Context (/api/v1/posts*, /posts/bulk, /posts/bulk/preview, PATCH /posts/{id}, /posts/batches/{id})
│   │   ├── library_handler.go          # Content Library (/api/v1/library*, /library/{id}/schedule, /restore)
│   │   ├── channel_handler.go          # Channel Context (/api/v1/channels*)
│   │   ├── connect_handler.go          # Kết nối tài khoản theo nền tảng (/api/v1/auth/{platform}/login, /callback)
│   │   ├── facebook_handler.go         # Facebook sign-in/link & Webhook (/api/v1/auth/facebook/{signin,link,exchange-token}, /api/v1/webhooks/facebook)
│   │   ├── media_handler.go            # Media Context (/api/v1/media/*)
│   │   ├── ai_handler.go               # AI Content Context (/api/v1/ai/generate)
│   │   ├── system_handler.go           # Observability Context (/healthz, /api/v1/stats)
│   │   └── ui_dashboard.go             # Embedded HTML Dashboard
│   ├── platform/                       # SECONDARY ADAPTERS
│   │   ├── registry.go                 # BuildFromConfig: đăng ký mọi adapter nền tảng
│   │   ├── rest/                       # HTTP client dùng chung cho các adapter mới: không redirect, không lộ địa chỉ trong lỗi
│   │   ├── youtube/                    # YouTube Data API v3: kết nối kênh, tải video theo phiên; youtubetest = YouTube giả cho test
│   │   ├── tiktok/                     # TikTok Content Posting API: kết nối tài khoản, gửi video vào hộp thư; tiktoktest = TikTok giả cho test
│   │   └── facebook/                   # Meta Graph API v20.0 implementing PublisherPort & ConnectorPort
│   │       ├── adapter.go              # PublisherAdapter (implements domain.PublisherPort)
│   │       ├── connector.go            # Kết nối Page (implements domain.ConnectorPort)
│   │       ├── client.go               # HTTP Client, Rate-Limit Header Parser (X-Page-Usage)
│   │       ├── auth.go                 # OAuth2, Token Exchange (60 ngày) & Debug Token
│   │       ├── publisher.go            # Đăng Text, Link, Photo, Album, Chunked Video & Reel
│   │       └── errors.go               # GraphAPIError (implements domain.PublisherError)
│   ├── worker/                         # APPLICATION ORCHESTRATION: Queue Worker & Cron Scheduler
│   │   ├── scheduler.go                # Quét bài đến hạn (FOR UPDATE SKIP LOCKED) & Check Token qua PublisherRegistry
│   │   └── processor.go                # Worker Pool 2 tầng (FAST / HEAVY) gọi PublisherPort & Exponential Backoff
│   ├── database/                       # SECONDARY ADAPTER: Repository & Custom Postgres Driver
│   │   ├── repository.go               # Store interface, PostgresStore & InMemoryStore (test double)
│   │   ├── repository_posts.go         # QueryPosts / CreatePostsBatch (tx) / UpdatePost (CAS) / GetPostBatch cho cả hai store
│   │   ├── migrator.go                 # Quản lý bảng schema_migrations
│   │   └── pgdriver/driver.go          # Custom PostgreSQL Wire Protocol v3.0 Driver (SCRAM-SHA-256)
│   ├── infra/                          # SECONDARY ADAPTERS: Hạ tầng kỹ thuật
│   │   ├── redis/client.go             # Custom RESP2 TCP Client (postpilot:queue:fast/heavy) + Memory Fallback
│   │   ├── storage/s3_minio.go         # Custom AWS Signature V4 Presigned PUT & Direct Upload
│   │   ├── ai/gemini.go                # Google Gemini Content Generator + Template Fallback
│   │   └── notifier/telegram.go        # Cảnh báo vận hành qua Telegram Bot API
│   ├── config/                         # Đọc cấu hình từ .env và biến môi trường
│   │   └── config.go
│   └── crypto/                         # Mã hóa Token bằng AES-256-GCM & Masking
│       └── aes.go
├── migrations/                         # SQL Migrations nhúng vào binary qua //go:embed
│   ├── embed.go
│   ├── 000001_init_schema.{up,down}.sql
│   ├── 000002_add_rate_limits_and_webhooks.{up,down}.sql
│   ├── 000003_refactor_channels_schema.{up,down}.sql
│   ├── 000004_add_organizations_and_rbac.{up,down}.sql
│   ├── 000005_oauth_states.{up,down}.sql
│   ├── 000006_post_batches.{up,down}.sql            # post_batches + idx_posts_org_channel_sched
│   └── 000007_content_library.{up,down}.sql         # library_items + posts.library_item_id/delete_after_publish
├── frontend/                           # Next.js 14 App Router Studio UI (:3000)
│   └── src/
│       ├── app/                        # RootLayout (layout.tsx) & Main Studio Page (page.tsx)
│       ├── components/                 # Header, ScheduleView, CalendarWeek, PostComposer, BulkComposer, SchedulePicker, TargetPicker, MediaUploader, PostDetailModal, …
│       ├── context/                    # ThemeContext (Dark/Light) & DialogContext (Modal/Toast)
│       └── lib/                        # API Client (api.ts), TypeScript Interfaces (types.ts), Utils
├── infra/                              # Shared Infrastructure Stack (/opt/infra trên VPS)
│   ├── docker-compose.yml              # shared-nginx, shared-certbot, shared-postgres, shared-redis, shared-minio
│   └── nginx/                          # Cấu hình Gateway Reverse Proxy tách 2 tên miền
│       ├── nginx.conf
│       └── conf.d/{frontend,backend}.conf
├── .github/workflows/                  # CI/CD Pipeline
│   └── docker-publish.yml              # Tự động build & push Backend/Frontend images lên GHCR
├── Dockerfile                          # Multi-stage build cho 3 Go binaries (fb-api, fb-worker, fb-migrate)
├── docker-compose.yml                  # Môi trường phát triển Local đầy đủ
└── docker-compose.prod.yml             # Stack ứng dụng Production (/opt/postpilot trên VPS)
```

---

## 2. Sơ Đồ Kiến Trúc DDD & Hexagonal (Ports & Adapters Graph)

Trong kiến trúc mới, **`internal/domain`** là trung tâm độc lập hoàn toàn với các nền tảng mạng xã hội. `internal/worker` và `internal/api` giao tiếp với các nền tảng bên ngoài thông qua giao diện trừu tượng `domain.PublisherPort` và `domain.PublisherRegistry`. Module `internal/platform/facebook` đóng vai trò là một **Secondary Adapter** thực thi `domain.PublisherPort`:

```mermaid
flowchart TB
    subgraph Primary ["Primary Adapters (Driving)"]
        FE["Next.js 14 Studio UI (:3000)"]
        subgraph API_Handlers ["internal/api (Modular HTTP Handlers)"]
            H_PUB["publishing_handler.go (/api/v1/posts*)"]
            H_CH["channel_handler.go (/api/v1/channels*)"]
            H_CONN["connect_handler.go (/api/v1/auth/{platform}/login, /callback)"]
            H_FB["facebook_handler.go (/api/v1/auth/facebook/signin, /link, /exchange-token)"]
            H_MED["media_handler.go (/api/v1/media/*)"]
            H_AI["ai_handler.go (/api/v1/ai/generate)"]
            H_SYS["system_handler.go (/healthz, /api/v1/stats)"]
        end
        FE -->|"REST API"| API_Handlers
    end

    subgraph Core ["Core Domain & Application Layer"]
        WORKER["internal/worker (Scheduler & Processor)"]
        subgraph Domain ["internal/domain (Post & Publishing Core)"]
            ENT_POST["Post Aggregate Root & PublishLog"]
            ENT_CH["Channel Entity (Platform, ExternalID)"]
            ENT_MED["MediaAsset & MediaAttachment"]
            PORT_PUB["PublisherPort & PublisherRegistry (Outbound Port)"]
        end
        WORKER --> Domain
        APP["internal/app/publishing (Service: targets, RBAC/approval, bulk plan, dispatch)"]
        API_Handlers --> APP
        APP --> Domain
        API_Handlers --> Domain
        API_Handlers --> WORKER
    end

    subgraph Secondary ["Secondary Adapters (Driven)"]
        FB_ADAPT["internal/platform/facebook (PublisherAdapter implements PublisherPort)"]
        DB_ADAPT["internal/database (PostgresStore & InMemoryStore)"]
        REDIS_ADAPT["internal/infra/redis (Fast/Heavy Queue & RateLimit Cache)"]
        S3_ADAPT["internal/infra/storage (MinIO / S3 SigV4)"]
        AI_ADAPT["internal/infra/ai (Gemini Content Generator)"]
        TELE_ADAPT["internal/infra/notifier (Telegram Alert)"]
    end

    PORT_PUB -.->|"Implemented by"| FB_ADAPT
    WORKER --> DB_ADAPT
    WORKER --> REDIS_ADAPT
    WORKER --> TELE_ADAPT
    API_Handlers --> DB_ADAPT
    API_Handlers --> REDIS_ADAPT
    API_Handlers --> S3_ADAPT
    API_Handlers --> AI_ADAPT
```

---

## 3. Kiến Trúc Hạ Tầng Triển Khai & CI/CD (2-Stack Production Topology)

Hệ thống Production trên VPS được phân tách thành **2 Docker Compose Stack độc lập** kết nối qua mạng nội bộ `infra-net`, kết hợp với luồng tự động build image qua **GitHub Actions (GHCR)**:

```mermaid
flowchart LR
    subgraph CICD ["GitHub Actions CI/CD (.github/workflows/docker-publish.yml)"]
        GitPush["Git Push (main / tags)"] --> Buildx["Docker Buildx"]
        Buildx --> GHCR_BE["ghcr.io/.../postpilot-backend"]
        Buildx --> GHCR_FE["ghcr.io/.../postpilot-frontend"]
    end

    subgraph Users ["Clients & External Actors"]
        Browser["Người vận hành (Trình duyệt)"]
        FBCrawler["Meta Graph API / Media Crawler"]
    end

    subgraph VPS ["Máy Chủ VPS (Docker Network: infra-net)"]
        subgraph InfraStack ["Stack 1: Hạ Tầng Dùng Chung (/opt/infra)"]
            Nginx["shared-nginx (:80, :443)"]
            Certbot["shared-certbot (Let's Encrypt SSL)"]
            Postgres[("shared-postgres (PostgreSQL 16 :5432)")]
            Redis[("shared-redis (Redis 7 :6379)")]
            MinIO[("shared-minio (S3 Storage :9000)")]
            Certbot -.->|"Gia hạn SSL định kỳ"| Nginx
        end

        subgraph AppStack ["Stack 2: Ứng Dụng PostPilot (/opt/postpilot)"]
            FE_Container["fbposter-frontend (Next.js :3000)"]
            API_Container["fbposter-api (Go API :8080)"]
            Worker_Container["fbposter-worker (Go Scheduler & Worker)"]
            Migrate_Container["fbposter-migrate (Go DB Migrator)"]
            UploadsVol[("Volume: uploads_data")]
        end
    end

    GHCR_FE -.->|"docker compose pull"| FE_Container
    GHCR_BE -.->|"docker compose pull"| API_Container
    GHCR_BE -.->|"docker compose pull"| Worker_Container
    GHCR_BE -.->|"docker compose pull"| Migrate_Container

    Browser -->|"postpilot.hexta.org"| Nginx
    Browser -->|"api-postpilot.hexta.org"| Nginx
    FBCrawler -->|"api-postpilot.hexta.org/fb-media/*"| Nginx

    Nginx -->|"Proxy pass :3000"| FE_Container
    Nginx -->|"Proxy pass :8080 (/api/v1/*, /healthz)"| API_Container
    Nginx -->|"Proxy pass :9000 (/fb-media/*)"| MinIO

    FE_Container -->|"SSR / Rewrite Proxy"| API_Container
    Migrate_Container -->|"1. Chạy SQL Migrations"| Postgres
    API_Container -->|"2. Đọc/Ghi dữ liệu"| Postgres
    API_Container -->|"LPUSH Queue & Rate-Limit"| Redis
    API_Container -->|"Presign / Upload"| MinIO
    API_Container --- UploadsVol
    Worker_Container -->|"ClaimDuePosts & Logs"| Postgres
    Worker_Container -->|"BRPOP Queue & Rate-Limit"| Redis
    Worker_Container --- UploadsVol
```

---

## 4. Sơ Đồ Luồng Xử Lý Nghiệp Vụ End-to-End (Sequence Diagram)

```mermaid
sequenceDiagram
    autonumber
    actor Admin as Người Vận Hành (Next.js Studio)
    participant Nginx as Nginx Gateway
    participant API as Go API Server (fb-api)
    participant AI as Gemini AI / S3 MinIO
    participant DB as PostgreSQL 16
    participant Redis as Redis 7 (FAST & HEAVY Queues)
    participant Worker as Go Worker & Scheduler (fb-worker)
    participant Port as PublisherPort (Facebook Adapter)
    participant Tele as Telegram Alert Bot

    rect rgb(235, 245, 255)
        Note over Admin,Port: Luồng 1: Kết nối Kênh phát sóng & Bảo mật Token (OAuth2 / Manual)
        Admin->>Nginx: Kết nối Kênh (OAuth2 hoặc POST /api/v1/channels)
        Nginx->>API: GET /api/v1/auth/facebook/callback (hoặc POST /api/v1/channels)
        API->>Port: Đổi sang Long-Lived User Token (60 ngày) & GET /me/accounts
        Port-->>API: Trả về danh sách Kênh + Access Token
        API->>API: Mã hóa Token bằng AES-256-GCM (12-byte Nonce)
        API->>DB: Upsert vào bảng channels (platform, external_id, encrypted_access_token)
        API-->>Admin: Redirect về FRONTEND_URL (?oauth=success) / Trả về MaskedToken
    end

    rect rgb(240, 255, 240)
        Note over Admin,Redis: Luồng 2: Soạn thảo AI, Upload Media & Đặt lịch bài viết
        Admin->>API: POST /api/v1/ai/generate (Chủ đề + Giọng điệu)
        API->>AI: Gọi Gemini API (hoặc Template Fallback)
        AI-->>Admin: Trả về nội dung bài viết gợi ý
        Admin->>API: POST /api/v1/media/upload (hoặc /api/v1/media/presign)
        API->>AI: Lưu ./uploads & Upload S3/MinIO qua chữ ký AWS SigV4
        API->>DB: Lưu bản ghi vào bảng media_assets
        AI-->>Admin: Trả về public_url
        Admin->>API: POST /api/v1/posts (channel_id, content, media_urls, scheduled_at, publish_now)
        API->>API: Post.PrepareForCreation(): phân loại QueueTier FAST hoặc HEAVY
        API->>DB: INSERT vào bảng posts (status = SCHEDULED hoặc QUEUED)
        opt Nếu publish_now = true
            API->>Redis: LPUSH ngay vào postpilot:queue:fast hoặc postpilot:queue:heavy
        end
    end

    rect rgb(255, 248, 235)
        Note over DB,Tele: Luồng 3: Quét lịch định kỳ, Xử lý Hàng đợi 2 tầng & Đăng bài qua PublisherPort
        loop Định kỳ mỗi 15 giây (Scheduler.ScanAndEnqueueDuePosts)
            Worker->>DB: SELECT ... FOR UPDATE SKIP LOCKED (status='SCHEDULED' hoặc 'FAILED' đến hạn retry)
            DB-->>Worker: Cập nhật nguyên tử sang status='QUEUED' & trả về danh sách bài
            Worker->>Redis: LPUSH vào postpilot:queue:fast hoặc postpilot:queue:heavy
        end

        Worker->>Redis: Worker Pool (4 FAST + 2 HEAVY + 2 UPLOAD goroutines) gọi BRPOP
        Worker->>DB: StartPost: QUEUED -> PROCESSING với publish_run mới; job không khớp publish_run thì bỏ
        Worker->>Redis: Kiểm tra Rate-Limit cache (postpilot:ratelimit:channel:<id>)
        alt Rate Limit >= 80% (Ngưỡng bảo vệ Kênh)
            Worker->>DB: Hoãn bài viết 5 phút (status='FAILED', next_retry_at = NOW() + 5m)
        else Rate Limit < 80% (An toàn)
            Worker->>DB: Lấy Channel Token qua app/credentials (làm mới nếu sắp hết hạn)
            Worker->>Port: PublisherRegistry.Get(channel.Platform) -> Publish(ctx, PublishRequest)
            Port-->>Worker: Phản hồi PublishResult (ExternalPostID, Steps, RateLimitUsage)
            Worker->>DB: Đánh dấu status='PUBLISHED' trước mọi việc khác
            Worker->>Redis: SETEX cập nhật chỉ số Rate-Limit (TTL 900s)
            Worker->>DB: Lưu publish_logs, cập nhật rate_limit_*
        else Nền tảng còn đang xử lý (PublishResult.Pending)
            Worker->>DB: status='AWAITING_PLATFORM', giữ publish handle; vòng hỏi lại tiếp tục từ đây
        else Không rõ bài đã lên hay chưa (mất kết nối sau khi gửi)
            Worker->>DB: status='FAILED', outcome_unknown = TRUE, không hẹn thử lại
            Worker->>Tele: Báo "Chưa rõ đã đăng hay chưa"
        else Nền tảng báo chạm giới hạn (LimitedError)
            Worker->>Redis: SET postpilot:hold:channel hoặc postpilot:hold:platform đến giờ hết giới hạn
            Worker->>DB: status='FAILED', mã 429, hẹn next_retry_at, không trừ lượt thử (API trả waiting_until)
        else Lỗi tạm thời (PublisherError.IsRetryable() == true)
            Worker->>DB: Tính Exponential Backoff (1p -> 5p -> 15p) & hẹn next_retry_at
        else Lỗi vĩnh viễn (IsTokenExpired() hoặc retry_count >= max_retries)
            Worker->>DB: Đánh dấu post='FAILED' (và channel token_status='EXPIRED' nếu token không còn dùng được)
            Worker->>Tele: Bắn cảnh báo Markdown khẩn cấp tới Admin qua Telegram
        end
    end
```

---

## 5. Vòng Đời Trạng Thái Bài Viết (Post State Machine)

Được định nghĩa trong [`internal/domain/post.go`](../internal/domain/post.go) và điều phối bởi [`internal/worker/scheduler.go`](../internal/worker/scheduler.go) cùng [`internal/worker/processor.go`](../internal/worker/processor.go):

```mermaid
stateDiagram-v2
    [*] --> SCHEDULED : POST /api/v1/posts (publish_now = false)
    [*] --> QUEUED : POST /api/v1/posts (publish_now = true)
    SCHEDULED --> QUEUED : Scheduler quét định kỳ 15s (scheduled_at <= NOW)
    SCHEDULED --> QUEUED : POST /api/v1/posts/{id}/publish-now
    FAILED --> QUEUED : publish-now (bài chưa rõ kết quả cần resend=true)
    SCHEDULED --> CANCELLED : POST /api/v1/posts/{id}/cancel (Post.CanCancel)
    FAILED --> CANCELLED : POST /api/v1/posts/{id}/cancel (Post.CanCancel)
    QUEUED --> PROCESSING : Worker BRPOP từ Redis (StartPost)
    PROCESSING --> FAILED : Rate Limit >= 80% (Tự động hẹn next_retry_at + 5 phút)
    PROCESSING --> FAILED : Nền tảng tạm không nhận thêm bài (tạm hoãn, không trừ lượt thử)
    PROCESSING --> PUBLISHED : PublisherPort trả về ExternalPostID thành công
    PROCESSING --> AWAITING_PLATFORM : Nền tảng đã nhận đủ và còn xử lý
    AWAITING_PLATFORM --> PUBLISHED : Hỏi lại, nền tảng xác nhận bài đã lên
    AWAITING_PLATFORM --> FAILED : Nền tảng báo hỏng, lỗi đáng thử lại
    AWAITING_PLATFORM --> FAILED_PERM : Nền tảng báo hỏng hẳn, hoặc chưa xác nhận sau 24 giờ
    AWAITING_PLATFORM --> CANCELLED : cancel, chỉ khi chủ tài khoản mới là người đăng (hộp thư TikTok)
    PROCESSING --> FAILED : Lỗi tạm thời (retry_count < max_retries, Backoff 1m/5m/15m)
    FAILED --> QUEUED : Scheduler quét lại khi next_retry_at <= NOW
    PROCESSING --> FAILED_PERM : Lỗi vĩnh viễn (Token Expired) hoặc hết lượt retry (Gửi cảnh báo Telegram)
    PROCESSING --> FAILED_PERM : Chưa rõ kết quả hoặc tiến trình bị ngắt (outcome_unknown, không tự thử lại)
    QUEUED --> FAILED_PERM : Kẹt trong hàng đợi và trễ hơn 24 giờ
    PUBLISHED --> [*]
    CANCELLED --> [*]
```

### Lượt đăng (run), phục hồi và bài chưa rõ kết quả

- **Lượt đăng.** `posts.publish_run` là một id ngẫu nhiên, đổi mỗi khi bài vào hàng đợi, bắt đầu đăng, được sửa, kết thúc một lượt hoặc bị phục hồi. Job trong Redis mang id này. `Store.StartPost` chỉ chuyển `QUEUED` → `PROCESSING` khi id còn khớp, nên một job lặp hoặc job cũ bị bỏ và mỗi id chỉ được đăng một lần. Chỉ lượt đang giữ id mới ghi được kết quả; riêng `MarkPostPublished` thắng ở mọi trạng thái vì bài đã công khai.
- **Dấu hiệu sống.** Lượt đang chạy gia hạn `updated_at` mỗi 30 giây. Không gia hạn được trong 4 phút, hoặc bài không còn là của mình, thì lượt tự dừng.
- **Phục hồi** ([`internal/worker/recovery.go`](../internal/worker/recovery.go), mỗi phút, lần đầu sau 5 phút):
  - `PROCESSING` không có dấu hiệu sống trong 5 phút → `FAILED`, chưa rõ kết quả, có cảnh báo. Nếu bài có publish handle và còn lượt thử thì chỉ hẹn thử lại: lượt sau tiếp tục đúng lần đăng đó. Lượt chỉ hỏi lại nền tảng theo yêu cầu của người (`NOT_CONFIRMED`) thì không hẹn gì: bài giữ nguyên, vì người đó mới quyết định có đăng mới hay không.
  - `QUEUED` quá 10 phút → đẩy lại job với cùng id.
  - `QUEUED` quá 10 phút và trễ hơn 24 giờ → `FAILED`, có cảnh báo. Chưa gửi gì nên vẫn sửa và đăng lại được. Bài chỉ chờ hỏi lại nền tảng (`NOT_CONFIRMED`) thì vẫn được đẩy lại job.
- **Chưa rõ kết quả** (`posts.outcome_unknown`, trả ra API là `publication_unconfirmed`). Yêu cầu đăng đã gửi đi nhưng không có câu trả lời rõ ràng, nên bài có thể đã công khai. Hệ thống không tự thử lại; không sửa, đổi lịch hay gỡ lịch được. Người có quyền duyệt kiểm tra trên kênh rồi đăng lại bằng `resend=true`, hoặc huỷ bài.
- **Nền tảng hoàn tất sau** (TikTok, YouTube). Bài ở `AWAITING_PLATFORM` không sửa hay đăng lại được, và chỉ huỷ được khi chủ tài khoản mới là người đăng. Vòng hỏi lại ([`internal/worker/polling.go`](../internal/worker/polling.go)) chạy ở worker mỗi 15 giây, tối đa 8 workspace cùng lúc, mỗi lượt tối đa 10 bài hoặc 1 phút:
  - `Store.ClaimPoll` giữ bài trong 3 phút (`next_poll_at`), nên hai worker không hỏi cùng một bài và một worker chết tự mất quyền giữ.
  - Hỏi mỗi 30 giây trong 10 phút đầu, mỗi 2 phút đến hết giờ đầu, sau đó mỗi 10 phút. Sau 24 giờ hỏi thêm một lần, rồi chuyển `FAILED`, chưa rõ kết quả.
  - Kênh mất kết nối thì chỉ chờ, không gọi nền tảng; kết nối lại trong 24 giờ thì hỏi tiếp.
- **Publish handle** (`posts.encrypted_publish_handle`) là mã nhận dạng lần đăng đang mở ở nền tảng, ví dụ `publish_id` hay địa chỉ upload. Còn handle thì mọi lượt sau chỉ hỏi hoặc tiếp tục lần đăng đó, không tạo lần đăng mới, nên `publish-now` không cần `resend=true`. Khi nền tảng không xác nhận sau 24 giờ hoặc từ chối hẳn (`publication_state = NOT_CONFIRMED`), chỉ người có quyền duyệt đi tiếp được: hỏi lại, hoặc `resend=true` để hỏi lại rồi đăng mới nếu vẫn không xác nhận. Nền tảng từng từ chối mà nay xử lý tiếp thì bài về `AWAITING_PLATFORM` với 24 giờ mới. Worker bỏ handle cũ và đánh dấu `outcome_unknown` trong một câu lệnh (`Store.DropPublishHandle`), ngay trước khi mở lần đăng mới. Bị chặn trước lúc đó (kênh mất kết nối, thiếu tệp, đang tạm hoãn) thì bài giữ nguyên. Giá trị của handle là bí mật: worker xoá chúng, và các phần dài của địa chỉ (đường dẫn, tham số), khỏi lỗi, `publish_logs`, log và thông báo.
- **Chủ tài khoản tự đăng** (hộp thư TikTok, [`internal/worker/handover.go`](../internal/worker/handover.go)). Adapter trả `Pending` kèm `HandedOver` khi nền tảng đang chờ chủ tài khoản.
  - Worker ghi điều đó vào bài (`Store.MarkPostHandedOver`, `publication_state = HANDED_OVER`), báo Telegram đúng một lần, rồi hỏi tiếp như thường.
  - Dấu "đã báo" là khoá `.told` trong publish handle. Khoá bắt đầu bằng dấu chấm là của worker: adapter không thấy và không ghi đè được. Telegram không trả lời thì lần hỏi sau báo lại; worker chết giữa lúc báo và lúc ghi dấu thì có thể báo hai lần, không bao giờ mất tin.
  - Sau 24 giờ mà video vẫn chờ thì bài thành `NOT_POSTED`; các nút và quy tắc như `NOT_CONFIRMED`.
  - Adapter khai báo `domain.OwnerPublisher`: API dựa vào đó để cho huỷ bài đang chờ (`Store.CancelAwaitingPost`, một câu lệnh có điều kiện). Nếu chủ tài khoản vẫn đăng thì `PUBLISHED` thắng.
- **Video TikTok** ([`internal/platform/tiktok`](../internal/platform/tiktok)) đi bằng một yêu cầu, và TikTok chỉ cho mã `publish_id` trong câu trả lời. Chỉ những mã lỗi đã liệt kê mới có nghĩa là chưa gửi gì; lỗi 5xx, mã lạ, mất câu trả lời hoặc không lưu được mã đều là chưa rõ kết quả, và chỉ người có quyền duyệt mới gửi video thứ hai được.
- **Adapter của nền tảng hoàn tất sau** gọi `PublishRequest.SaveHandle` trước yêu cầu đầu tiên có thể làm bài công khai, hoặc ngay sau câu trả lời nếu nền tảng chỉ cho mã ở đó, và dừng khi lưu lỗi. Với `PublishRequest.OnlyAsk` (*Kiểm tra lại*) adapter chỉ hỏi, không gửi phần còn thiếu của một lần tải lên. Kết quả trả về bằng `Pending`, `PublishedWithoutID` hoặc `Dead`; trả `domain.ErrOutcomeUnknown` khi nền tảng không còn biết lần đăng.
- **Tạm hoãn vì giới hạn của nền tảng** ([`internal/worker/held.go`](../internal/worker/held.go)). Adapter có `HasLimits` báo giới hạn bằng `domain.LimitedError`: phạm vi (kênh, hay cả nền tảng vì mọi workspace dùng chung ứng dụng) và chờ bao lâu. Bài thành `FAILED` với mã 429 và `next_retry_at`, không trừ lượt thử; API tính ra `waiting_until`, studio hiện *Tạm hoãn*, thống kê coi là đã lên lịch.
  - Giờ hết giới hạn nằm trong Redis (`postpilot:hold:channel:<id>`, `postpilot:hold:platform:<nền tảng>`), nên các bài khác cùng phạm vi chờ luôn, không gọi nền tảng. Mất Redis thì bài vẫn được thử và nền tảng tự trả lời.
  - Hết giờ chờ thì mỗi workspace có một bài hỏi trước, các bài khác của workspace đó chờ thêm 1 phút; bài đó dừng trước khi gọi nền tảng thì bài sau hỏi ngay. Workspace này không chờ workspace kia. Bị từ chối tiếp vì giới hạn thì cả phạm vi chờ gấp đôi lần trước, tối đa 1 giờ. Bấm *Thử lại ngay* khi chưa hết giờ chờ mà vẫn bị từ chối thì chờ lại đúng bằng lần trước. Nền tảng nhận một bài mới, hoặc 1 giờ không từ chối, thì tính lại từ đầu.
  - Lần thử kế tiếp muộn hơn 24 giờ kể từ giờ hẹn hoặc giờ duyệt thì bài hỏng hẳn, có cảnh báo. Phải chờ hơn 1 giờ thì báo Telegram, một lần cho mỗi đợt chờ.
  - Hạn mức dùng chung cho mọi workspace (`domain.SharedQuota`): mỗi workspace chỉ dùng được một phần. Số lượt đã bắt đầu đăng đếm trong `postpilot:share:<nền tảng>:<kỳ>:<workspace>`.
- **Video YouTube** ([`internal/platform/youtube`](../internal/platform/youtube)) đi trong đúng một phiên tải lên. Địa chỉ phiên được lưu làm publish handle trước byte đầu tiên, và từ đó chỉ dùng phiên này. Phiên luôn trả lời được đã nhận bao nhiêu byte và mã của video khi đã đủ, nên mất mạng, worker chết hay token hết hạn giữa chừng không tạo ra video thứ hai. `PUBLISHED` nghĩa là YouTube đã xử lý xong: trước đó người xem chưa thấy gì.
- **Hàng đợi tải tệp.** Nền tảng mà worker tự gửi tệp (`SendsFiles`) có hàng đợi riêng `postpilot:queue:upload`: vòng lặp FAST hoặc HEAVY nhận phải job như vậy thì chuyển sang đó, nên video đang tải lên không giữ chỗ của bài Facebook. `posts.queue_tier` không đổi.
- **Tệp của bài.** Với nền tảng chỉ nhận tệp trong PostPilot (`OwnMediaOnly`), worker tìm tệp theo `public_url` trong đúng workspace trước mỗi lần đăng mới. Tệp bị ghi lại sau khi duyệt thì bài dừng hẳn. Nền tảng mà worker tự gửi tệp (`SendsFiles`) đọc tệp qua `PublishRequest.OpenMedia`, không qua địa chỉ công khai. Nền tảng tự tải tệp (TikTok) nhận địa chỉ từ `PublishRequest.MediaAddress`: ghép từ khoá lưu trữ của tệp và địa chỉ công khai hiện tại, vì bài cũ có thể còn mang địa chỉ cũ, kèm tham số `x-start` mới cho mỗi lần đăng để cache không trả bản cũ của tệp. TikTok tải tệp sau lần kiểm tra cuối của worker, nên khi video tới hộp thư worker xem lại tệp một lần nữa; tệp đã bị ghi lại sau khi duyệt thì tin Telegram có thêm cảnh báo.
- **Đúng tài khoản.** Tài khoản đứng sau một token có thể đổi sang kênh khác. Với nền tảng khai báo `AccountMoves`, worker hỏi nền tảng token đang dùng kênh nào trước mỗi lần đăng mới. Khác kênh đã kết nối thì không gửi gì bằng token đó và kênh thành `EXPIRED`; chưa ghi được, hoặc kênh vừa được kết nối lại, thì bài thử lại sau. Mọi nghi ngờ khác để cho chính lần đăng trả lời. Bài vượt phần hạn mức của workspace thì dừng trước câu hỏi này.
- **Adapter** bọc lỗi bằng `domain.NothingPublic` khi chắc chắn chưa có gì công khai (không kết nối được, hoặc lỗi ở bước tải ảnh/video trước yêu cầu đăng). Mọi lỗi không rõ khác sau khi đã gửi được coi là chưa rõ kết quả.
- **Tắt tiến trình.** Tín hiệu dừng chỉ ngắt các vòng lặp. Lượt đang chạy có thêm 25 giây ở worker (10 giây ở API), sau đó bị ngắt và có 10 giây để ghi kết quả.

### Bài soạn sẵn & xoá mềm sau khi đăng

`library_items` là nội dung dùng lại được; **lên lịch sao chép** nó thành `posts` thường (`library_item_id`, `delete_after_publish`) qua cùng `publishing.Service.Create` nên luật phê duyệt/RBAC không đổi. Khi worker gọi `Store.MarkPostPublished`, store (một giao dịch) khoá dòng theo thứ tự **mục thư viện → bài** (cùng thứ tự với `ON DELETE SET NULL` của `DeleteLibraryItem`, nên không thể deadlock), ghi `PUBLISHED`, rồi tăng `publish_count`/`last_published_at` của mục và, nếu bài mang `delete_after_publish`, đặt `archived_at` (xoá mềm → mục **Đã đăng**). Phần cập nhật thư viện nằm trong *savepoint*: lỗi ở đó chỉ ghi cảnh báo và **không bao giờ** làm mất trạng thái `PUBLISHED` (bài đã lên Facebook). Gọi lại cho bài đã `PUBLISHED` không đếm trùng. "Giữ lại" (`restore`) bỏ luôn cờ `delete_after_publish` của các bài đang chờ đăng thuộc mục, nên quyết định giữ nội dung là bền. `library_item_id` của bài chỉ được lưu khi mục thuộc đúng tổ chức (id lạ/khác tổ chức được lưu rỗng).

### Lưu trữ media (S3 / MinIO / Cloudflare R2)

`internal/infra/storage` dùng chung một client S3 Signature V4 viết bằng stdlib; `storage.NewFromConfig` chọn `STORAGE_PROVIDER=s3` (mặc định) hoặc `r2` (endpoint `https://<account>.r2.cloudflarestorage.com`, vùng `auto`). Cấu hình thiếu không làm API dừng: `Configured()` trả `false`, upload trả `503` và `/healthz` báo `storage_configured:false`. Worker cần cùng cấu hình này: nó đọc tệp để gửi cho nền tảng, và ghi nhà cung cấp, host, bucket vào log lúc khởi động.

---

### Tuỳ chọn riêng của nền tảng

`platform_options` giữ những gì chỉ một nền tảng cần, ví dụ tiêu đề và chế độ hiển thị của YouTube. Bài đăng chỉ có tuỳ chọn của nền tảng mình; bài soạn sẵn có thể có của nhiều nền tảng. Domain không biết các trường này, trừ `YOUTUBE.title` mà phần tìm trong kho cần: adapter khai báo `domain.PostRules` để đọc, chuẩn hoá và kiểm tra, cùng với giới hạn của nền tảng về nội dung. Kiểm tra chạy khi tạo, sửa, lên lịch từ thư viện, và một lần nữa ngay trước khi đăng.

## 6. Sơ Đồ Thực Thể Cơ Sở Dữ Liệu (PostgreSQL ER Diagram)

Cơ sở dữ liệu PostgreSQL 16 được quản lý qua các bản migration `000001` → `000007`. Sơ đồ dưới đây mô tả lõi publishing; migration `000004` bổ sung `users`, `organizations`, `organization_members`, `organization_invitations`, `channel_groups`, `channel_group_items`, `channel_group_permissions`, `post_approvals`, `audit_logs` cùng cột `organization_id`/`batch_id`/review trên `posts`; `000005` thêm `oauth_states`; `000006` thêm `post_batches` (lô bài: `name`, `kind` BULK|FANOUT, `schedule_plan` JSONB, `item_count`) được `posts.batch_id` tham chiếu mềm, và chỉ mục `idx_posts_org_channel_sched (organization_id, channel_id, scheduled_at)` phục vụ lịch theo khoảng thời gian và phát hiện trùng giờ; `000007` thêm `library_items` (bài soạn sẵn: `title`, `channel_id` tuỳ chọn, nội dung/media, `publish_count`, `last_published_at`, `archived_at` = xoá mềm) và hai cột trên `posts`: `library_item_id` (FK `ON DELETE SET NULL`) cùng `delete_after_publish`; `000016` thêm `publish_run`, `outcome_unknown` và chỉ mục `idx_posts_in_flight` cho lượt đăng và phục hồi; `000017` thêm `encrypted_publish_handle`, `awaiting_since`, `next_poll_at` cho nền tảng hoàn tất sau; `000019` và `000020` thêm `platform_options` vào `posts` và `library_items`:

```mermaid
erDiagram
    channels ||--o{ posts : "channel_id (ON DELETE CASCADE)"
    channels ||--o{ publish_logs : "channel_id (ON DELETE CASCADE)"
    posts ||--o{ publish_logs : "post_id (ON DELETE CASCADE)"

    channels {
        uuid id PK
        varchar platform "FACEBOOK | YOUTUBE | TIKTOK | …"
        varchar external_id "External Platform ID (UK with platform)"
        varchar name
        varchar category
        text encrypted_access_token "AES-256-GCM Base64"
        varchar token_status "ACTIVE | EXPIRED | REVOKED"
        timestamptz token_expires_at "hạn của access token; NULL = không rõ hoặc không hết hạn"
        text encrypted_refresh_token "AES-256-GCM gắn với kênh; rỗng = không có"
        timestamptz refresh_token_expires_at "NULL = không rõ hoặc không hết hạn"
        timestamptz last_checked_at
        int rate_limit_call_count
        int rate_limit_total_time
        int rate_limit_total_cputime
        boolean is_active
        timestamptz created_at
        timestamptz updated_at
    }

    posts {
        uuid id PK
        uuid channel_id FK
        text content
        text link_url
        varchar media_type "NONE | LINK | IMAGE | ALBUM | VIDEO | REEL"
        jsonb media_urls "Mảng URL ảnh/video"
        jsonb platform_options "tuỳ chọn của nền tảng của bài, ví dụ tiêu đề YouTube"
        varchar status "DRAFT | PENDING_APPROVAL | REJECTED | SCHEDULED | QUEUED | PROCESSING | AWAITING_PLATFORM | PUBLISHED | FAILED | CANCELLED"
        varchar queue_tier "FAST | HEAVY"
        timestamptz scheduled_at
        timestamptz published_at
        varchar external_post_id
        int retry_count
        int max_retries
        timestamptz next_retry_at
        int last_error_code
        text last_error_message
        text publish_run "id ngẫu nhiên của lượt đăng hiện tại"
        boolean outcome_unknown "đã gửi nhưng chưa rõ bài có công khai không"
        text encrypted_publish_handle "AES-256-GCM gắn với bài; rỗng = không có lần đăng đang mở"
        timestamptz awaiting_since "vào AWAITING_PLATFORM lúc nào"
        timestamptz next_poll_at "lần hỏi nền tảng kế tiếp, cũng là quyền giữ của một worker"
        varchar created_by
        timestamptz created_at
        timestamptz updated_at
    }

    publish_logs {
        uuid id PK
        uuid post_id FK
        uuid channel_id FK
        int attempt_number
        varchar action "FEED_POST | PHOTO_POST | VIDEO_INIT | VIDEO_TRANSFER | VIDEO_FINISH | REEL_*"
        int http_status
        int error_code
        int error_subcode
        text request_summary
        text response_body
        bigint duration_ms
        timestamptz created_at
    }

    media_assets {
        uuid id PK
        varchar file_name
        varchar storage_key UK
        text public_url
        varchar mime_type
        bigint file_size_bytes
        int duration_seconds
        timestamptz created_at
    }

    schema_migrations {
        varchar version PK
        varchar name
        timestamptz applied_at
    }

    webhook_events {
        uuid id PK
        varchar object_type
        varchar external_id
        varchar event_type
        jsonb payload
        boolean processed
        timestamptz created_at
    }

    ai_generation_logs {
        uuid id PK
        text topic
        varchar tone
        text generated_content
        varchar model_used
        timestamptz created_at
    }
```

---

## 7. Các Quyết Định Thiết Kế Kỹ Thuật Đặc Trưng Của Codebase

1. **DDD & Hexagonal Architecture (Ports & Adapters)**:
   - Core Domain (`internal/domain`) định nghĩa các khái niệm trừu tượng (`Channel`, `Post`, `MediaAsset`, `MediaAttachment`, `PublisherPort`, `PublisherError`).
   - Mọi tương tác mạng xã hội đều đi qua `PublisherPort`, cho phép bổ sung các adapter mới (LinkedIn, TikTok, X) mà không phải sửa đổi logic trong `internal/worker` hay `internal/domain`.
2. **Zero External Go Dependencies (`go.mod` thuần Standard Library)**:
   - **PostgreSQL Driver tự viết** (`internal/database/pgdriver/driver.go`): Cài đặt trực tiếp giao thức PostgreSQL Wire Protocol v3.0 qua TCP, hỗ trợ xác thực `SCRAM-SHA-256`, `MD5` và Simple Query Protocol.
   - **Redis RESP2 Client tự viết** (`internal/infra/redis/client.go`): Giao tiếp TCP trực tiếp bằng giao thức RESP2 (`LPUSH`, `BRPOP`, `LLEN`, `SETEX`, `GET`, `DEL`).
   - **S3 AWS Signature V4 tự viết** (`internal/infra/storage/s3_minio.go`): Tự tính toán chữ ký `AWS4-HMAC-SHA256` để tạo Presigned PUT URL và upload trực tiếp lên MinIO/AWS S3.
3. **Cơ chế Graceful In-Memory Fallback**:
   - Khi chạy local/test mà không bật PostgreSQL hoặc Redis, cả `fb-api` và `fb-worker` tự động chuyển sang `InMemoryStore` và bộ nhớ đệm trong `redis.Client`.
4. **Bảo mật Token bằng AES-256-GCM** (`internal/crypto/aes.go`):
   - Access Token của mọi `Channel` luôn được mã hóa xác thực bằng `AES-256-GCM` với Nonce 12-byte ngẫu nhiên trước khi lưu xuống DB và luôn bị ẩn (`json:"-"`) khi trả JSON qua REST API, chỉ hiển thị chuỗi che `MaskToken`.
   - Refresh token được mã hóa bằng `EncryptBound`: bản mã gắn với workspace, nền tảng và tài khoản, nên chép sang kênh hay cột khác sẽ không giải mã được.
   - Publish handle cũng được mã hóa bằng `EncryptBound`, gắn với workspace và bài: chép sang bài hay workspace khác sẽ không mở được.
   - `internal/app/credentials` là nơi duy nhất đổi token đã lưu thành token dùng được. Token sắp hết hạn (còn dưới 5 phút) được làm mới trước khi dùng, mỗi kênh chỉ một tiến trình làm một lúc (advisory lock của PostgreSQL). Kết quả chỉ được ghi khi refresh token trong DB vẫn là token vừa dùng, nên một lần kết nối lại luôn thắng.
   - Kênh có refresh token chỉ chuyển sang `EXPIRED` khi chính refresh token không còn dùng được, hoặc tài khoản đứng sau nó đã đổi sang kênh khác; lỗi mạng hoặc access token bị từ chối sớm không ngắt kết nối kênh. Kênh không có refresh token (Fanpage) giữ quy tắc cũ.
   - Xoá kênh có refresh token (`Store.RemoveChannel`): kiểm tra và xoá trong một giao dịch, giữ đúng khoá của việc làm mới token, nên không có lượt làm mới hay lượt đăng nào chen vào. Kênh đã xoá rồi mới thu hồi quyền ở nền tảng (`domain.AccessRevoker`); thu hồi lỗi không phục hồi kênh.
5. **Chống trùng lặp khi Scale nhiều Worker (`SELECT ... FOR UPDATE SKIP LOCKED`)**:
   - Hàm `PostgresStore.ClaimDuePosts` sử dụng CTE nguyên tử kết hợp khóa dòng `FOR UPDATE SKIP LOCKED`, đảm bảo nhiều container `fb-worker` chạy song song không bao giờ bốc trùng một bài đăng. Mỗi lượt lấy tối đa 50 bài của mỗi workspace, bài đến hạn trước đi trước; bài thử lại đến hạn vào giờ thử lại. Job lặp trong Redis bị chặn ở `StartPost` nhờ `publish_run`.
6. **Hàng đợi 2 tầng (`FAST` vs `HEAVY`) & Bảo vệ Rate-Limit tự động**:
   - Tách biệt hàng đợi `postpilot:queue:fast` (4 goroutines cho Text, Link, Ảnh, Album) và `postpilot:queue:heavy` (2 goroutines cho Video Chunked 3 bước & Reels). `postpilot:queue:upload` (2 goroutines) nhận bài của nền tảng mà worker tự tải tệp lên.
   - Tự động cập nhật `RateLimitUsage` từ adapter sau mỗi lần gọi API và chủ động hoãn bài đăng 5 phút nếu mức sử dụng chạm ngưỡng `80%`.

8. **Tầng Application Service cho Publishing (`internal/app/publishing`)**:
   - `Service.ResolveTargets` gom toàn bộ quy tắc chọn đích (một kênh / nhiều kênh / nhóm), kiểm tra tồn tại, quyền kênh (VIEWER bị từ chối, EDITOR không được `publish_now` trên nhóm bắt buộc duyệt) ở **một nơi** cho cả tạo đơn lẻ lẫn hàng loạt.
   - `Service.PlanBulk` tính giờ đăng từ `domain.SchedulePlan` + `Occupancy` (các bài đang chờ trên cùng kênh) mà không ghi dữ liệu; `Service.CreateBulk` ghi lô + bài trong một transaction (`Store.CreatePostsBatch`). Fan-out một nội dung lên nhiều kênh cũng đi qua transaction này với `kind = FANOUT`.
   - `Service.Update` cho phép sửa nội dung/đổi lịch bài `DRAFT|SCHEDULED|PENDING_APPROVAL|FAILED`; `Store.UpdatePost` dùng compare-and-set theo trạng thái để không ghi đè bài đã bị worker nhận (`QUEUED`/`PROCESSING`/`AWAITING_PLATFORM`).
   - HTTP handler chỉ còn giải mã JSON và ánh xạ `publishing.Error` → mã trạng thái.
