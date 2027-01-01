import type { Metadata } from "next";
import Link from "next/link";
import { PolicyContact, PolicyLayout } from "@/components/PolicyLayout";

export const metadata: Metadata = {
  title: "Chính sách quyền riêng tư | PostPilot",
  description: "Thông tin về dữ liệu PostPilot xử lý khi kết nối Facebook, YouTube và TikTok, lên lịch đăng bài và cách liên hệ về quyền riêng tư.",
};

export default function PrivacyPage() {
  return (
    <PolicyLayout
      title="Chính sách quyền riêng tư"
      description="Chính sách này giải thích cách PostPilot xử lý dữ liệu để kết nối Facebook Page, kênh YouTube và tài khoản TikTok, soạn nội dung và đăng bài theo lịch bạn thiết lập."
    >
      <section aria-labelledby="operator">
        <h2 id="operator">1. Phạm vi và liên hệ</h2>
        <p>Chính sách áp dụng cho ứng dụng PostPilot tại postpilot.hexta.org. Người vận hành PostPilot tiếp nhận câu hỏi và yêu cầu liên quan đến dữ liệu qua email:</p>
        <p><PolicyContact subject="PostPilot - Quyền riêng tư" /></p>
      </section>

      <section aria-labelledby="data">
        <h2 id="data">2. Dữ liệu được xử lý</h2>
        <ul>
          <li><strong>Tài khoản và workspace:</strong> email, tên, mật khẩu đã băm, workspace, membership và quyền trên nhóm kênh. Token đăng nhập và workspace đang chọn được lưu trong trình duyệt để gửi yêu cầu xác thực. Khi kết nối một nền tảng, cookie bảo mật và state dùng một lần được sử dụng để xác minh trình duyệt khởi tạo.</li>
          <li><strong>Thông tin Page kết nối:</strong> mã Page, tên, danh mục và thông tin quyền truy cập được Meta trả về khi bạn cấp quyền; mã và tên tài khoản Facebook đã kết nối; số người theo dõi Page và số lượt cảm xúc, bình luận, chia sẻ của bài đã đăng.</li>
          <li><strong>Kênh YouTube kết nối:</strong> mã kênh, tên kênh và quyền bạn đã cấp; mã, trạng thái xử lý và chế độ hiển thị của những video PostPilot tải lên.</li>
          <li><strong>Tài khoản TikTok kết nối:</strong> mã tài khoản TikTok cấp riêng cho ứng dụng, tên hiển thị và quyền bạn đã cấp; trạng thái của những video PostPilot gửi.</li>
          <li><strong>Thông tin xác thực:</strong> access token và refresh token dùng để thực hiện các thao tác với kênh bạn kết nối. Token được mã hóa khi lưu trong cơ sở dữ liệu.</li>
          <li><strong>Nội dung bạn cung cấp:</strong> văn bản, liên kết, ảnh, video, lịch đăng và các thông tin bài viết liên quan.</li>
          <li><strong>Dữ liệu vận hành:</strong> trạng thái đăng bài, mã bài viết trên nền tảng, thời điểm xử lý, phản hồi hoặc lỗi từ dịch vụ tích hợp và nhật ký cần cho việc kiểm tra sự cố.</li>
          <li><strong>Bộ nhớ của trình duyệt:</strong> ngoài token đăng nhập và workspace, trình duyệt lưu giao diện sáng hoặc tối và tùy chọn xếp lịch của bạn; trong lúc đăng nhập hoặc kết nối, trình duyệt giữ tạm trang bạn đang mở và nền tảng đang kết nối.</li>
          <li><strong>Thông tin liên hệ:</strong> email và nội dung bạn gửi khi yêu cầu hỗ trợ hoặc xóa dữ liệu.</li>
        </ul>
      </section>

      <section aria-labelledby="purpose">
        <h2 id="purpose">3. Mục đích sử dụng</h2>
        <p>PostPilot xử lý dữ liệu để hiển thị các kênh đã kết nối, soạn và lưu nội dung, quản lý lịch đăng, gửi bài lên Facebook, YouTube hoặc TikTok theo thao tác hoặc lịch bạn thiết lập, thông báo kết quả đăng, kiểm tra trạng thái token và hỗ trợ khắc phục sự cố.</p>
        <p>Dữ liệu nhận từ Google và TikTok chỉ được dùng cho các việc nêu trên. PostPilot không bán dữ liệu này, không dùng để quảng cáo và không dùng để huấn luyện mô hình AI.</p>
        <p>Khi bạn chủ động sử dụng tính năng hỗ trợ viết nội dung bằng AI, chủ đề và giọng văn bạn nhập được dùng để tạo nội dung gợi ý. Việc tạo nội dung không tự động đăng bài thay cho bạn.</p>
      </section>

      <section aria-labelledby="services">
        <h2 id="services">4. Dịch vụ tham gia xử lý dữ liệu</h2>
        <ul>
          <li><strong>Meta/Facebook:</strong> nhận các yêu cầu xác thực, kiểm tra quyền và nội dung đăng lên Page. Nội dung sau khi đăng chịu các cài đặt hiển thị và chính sách của Facebook.</li>
          <li><strong>YouTube (Google):</strong> PostPilot sử dụng YouTube API Services để đọc mã và tên kênh, tải lên những video bạn đăng và đọc trạng thái xử lý của chúng. Google xử lý dữ liệu theo <a href="http://www.google.com/policies/privacy" target="_blank" rel="noopener noreferrer" className="font-medium text-blue-700 underline underline-offset-4 dark:text-blue-300">Chính sách quyền riêng tư của Google</a>.</li>
          <li><strong>TikTok:</strong> nhận yêu cầu xác thực và địa chỉ của video để đưa video vào hộp thư TikTok của tài khoản. TikTok xử lý dữ liệu theo <a href="https://www.tiktok.com/legal/page/row/privacy-policy/vi" target="_blank" rel="noopener noreferrer" className="font-medium text-blue-700 underline underline-offset-4 dark:text-blue-300">Chính sách quyền riêng tư của TikTok</a>.</li>
          <li><strong>Hạ tầng lưu trữ:</strong> máy chủ, cơ sở dữ liệu và kho lưu trữ tệp do người vận hành cấu hình lưu nội dung, tệp tải lên và dữ liệu vận hành.</li>
          <li><strong>Google Gemini, khi được cấu hình:</strong> nhận chủ đề và giọng văn khi bạn sử dụng tính năng AI để tạo nội dung gợi ý.</li>
          <li><strong>Telegram, khi được cấu hình:</strong> nhận thông báo về bài đăng và kết nối, có thể bao gồm tên hoặc mã kênh, tên tài khoản đã kết nối kênh, đoạn đầu của bài viết, link bài đã đăng, mã bài viết và thông tin lỗi, gửi đến cuộc trò chuyện của người vận hành.</li>
          <li><strong>Ứng dụng AI bạn cho phép truy cập PostPilot:</strong> đọc những gì bạn có quyền xem (kênh cùng mã và tên tài khoản đã kết nối kênh, bài viết, bình luận, ghi chú duyệt bài, bản nháp, mã và link bài đã đăng, nhật ký đăng) và thao tác thay bạn. Dữ liệu đó do nhà cung cấp của ứng dụng xử lý theo chính sách của họ.</li>
        </ul>
        <p>Việc PostPilot sử dụng và chuyển thông tin nhận được từ các Google API tuân thủ <a href="https://developers.google.com/terms/api-services-user-data-policy" target="_blank" rel="noopener noreferrer" className="font-medium text-blue-700 underline underline-offset-4 dark:text-blue-300">Google API Services User Data Policy</a>, bao gồm các yêu cầu về Limited Use.</p>
        <p>Người vận hành chỉ xem dữ liệu nhận từ Google khi bạn đồng ý, khi cần để bảo đảm an toàn hoặc khi pháp luật yêu cầu. Với dữ liệu khác, người vận hành có thể truy cập để vận hành ứng dụng, giải quyết yêu cầu hỗ trợ và xử lý yêu cầu xóa. Việc xử lý tại các dịch vụ tích hợp còn tuân theo chính sách của từng nhà cung cấp.</p>
      </section>

      <section aria-labelledby="storage">
        <h2 id="storage">5. Lưu trữ và bảo vệ dữ liệu</h2>
        <p>Thông tin kênh, token, bài viết và nhật ký đăng được lưu cho đến khi bạn xóa kênh hoặc yêu cầu người vận hành xóa. Ứng dụng hiện không cung cấp thời hạn tự động xóa chung cho mọi loại dữ liệu.</p>
        <p>Khi bạn xóa một kênh trong PostPilot, thông tin kênh, token, bài viết, lịch đăng, mã video và nhật ký đăng của kênh đó bị xóa khỏi cơ sở dữ liệu. Với YouTube và TikTok, PostPilot đồng thời thu hồi quyền truy cập đã được cấp; nếu chưa thu hồi được, PostPilot báo để bạn tự gỡ quyền.</p>
        <p>Những dữ liệu sau không bị xóa theo kênh: tệp đã tải lên, bản nháp, tên và kế hoạch của các lô bài, nhật ký thao tác của workspace, và với Facebook là mã và tên tài khoản đã kết nối. Bạn có thể tự xóa bản nháp trong Kho nội dung, và yêu cầu người vận hành xóa phần còn lại.</p>
        <p>Nếu bạn thu hồi quyền truy cập YouTube trong tài khoản Google và không kết nối lại, dữ liệu của kênh đó được xóa trong vòng 30 ngày.</p>
        <p>Token được mã hóa khi lưu. Bạn không nên đưa mật khẩu, access token hoặc thông tin nhạy cảm vào nội dung bài viết, lời nhắc AI hay email hỗ trợ.</p>
      </section>

      <section aria-labelledby="choices">
        <h2 id="choices">6. Lựa chọn và yêu cầu của bạn</h2>
        <p>Bạn có thể ngừng sử dụng PostPilot, xóa kênh trong PostPilot, thu hồi quyền truy cập của ứng dụng trong phần cài đặt Facebook, trên <a href="https://security.google.com/settings/security/permissions" target="_blank" rel="noopener noreferrer" className="font-medium text-blue-700 underline underline-offset-4 dark:text-blue-300">trang bảo mật của Google</a> hoặc trong mục quản lý quyền ứng dụng của TikTok, và liên hệ người vận hành để yêu cầu kiểm tra, chỉnh sửa hoặc xóa dữ liệu liên quan đến mình.</p>
        <p>Thu hồi quyền ở phía nền tảng không tự động xóa ngay mọi dữ liệu đã lưu trong PostPilot. Xem <Link href="/data-deletion" className="font-medium text-blue-700 underline underline-offset-4 dark:text-blue-300">hướng dẫn yêu cầu xóa dữ liệu</Link> để biết cách gửi yêu cầu và phạm vi xử lý.</p>
      </section>

      <section aria-labelledby="updates">
        <h2 id="updates">7. Cập nhật chính sách</h2>
        <p>Chính sách sẽ được cập nhật khi cách vận hành hoặc xử lý dữ liệu của PostPilot thay đổi. Ngày cập nhật được hiển thị ở đầu trang. Nếu cần làm rõ nội dung chính sách, hãy liên hệ email nêu trên.</p>
      </section>
    </PolicyLayout>
  );
}
