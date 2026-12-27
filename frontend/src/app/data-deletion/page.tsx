import type { Metadata } from "next";
import { PolicyContact, PolicyLayout } from "@/components/PolicyLayout";

export const metadata: Metadata = {
  title: "Hướng dẫn xóa dữ liệu | PostPilot",
  description: "Cách xóa kênh, token và dữ liệu liên quan trong PostPilot, thu hồi quyền trên Facebook, YouTube, TikTok và theo dõi yêu cầu qua email.",
};

export default function DataDeletionPage() {
  return (
    <PolicyLayout
      title="Yêu cầu xóa dữ liệu"
      description="Bạn có thể tự xóa một kênh trong PostPilot, hoặc yêu cầu người vận hành xóa dữ liệu liên quan đến mình qua email. Yêu cầu qua email được tiếp nhận và xử lý thủ công."
    >
      <section aria-labelledby="request">
        <h2 id="request">1. Cách xóa dữ liệu</h2>
        <p><strong>Tự xóa một kênh:</strong> trong mục Kênh của PostPilot, bấm Xoá kênh. Thông tin kênh, token, bài viết, lịch đăng, mã video và nhật ký đăng của kênh đó bị xóa khỏi PostPilot, và quyền truy cập YouTube hoặc TikTok đã cấp được thu hồi; nếu chưa thu hồi được, PostPilot báo để bạn tự gỡ quyền. Những dữ liệu sau thì ở lại: tệp đã tải lên, bản nháp, tên và kế hoạch của các lô bài, nhật ký thao tác của workspace, và với Facebook là mã và tên tài khoản đã kết nối. Bản nháp bạn tự xóa trong Kho nội dung, phần còn lại hãy yêu cầu qua email.</p>
        <p><strong>Gửi yêu cầu qua email:</strong></p>
        <ol>
          <li>Gửi email đến <PolicyContact subject="PostPilot - Yêu cầu xóa dữ liệu" /> với tiêu đề <strong>PostPilot - Yêu cầu xóa dữ liệu</strong>.</li>
          <li>Cho biết tên và mã Facebook Page, kênh YouTube hoặc tài khoản TikTok đã kết nối, cùng thông tin đủ để người vận hành xác định dữ liệu liên quan. Nếu có nhiều kênh, hãy liệt kê những kênh thuộc phạm vi yêu cầu.</li>
          <li>Nêu rõ bạn muốn xóa toàn bộ dữ liệu liên quan hay chỉ một phần, chẳng hạn token kết nối, lịch đăng, bài viết hoặc tệp đã tải lên.</li>
        </ol>
        <p><strong>Không gửi mật khẩu, access token, App Secret hoặc giấy tờ tùy thân trong email yêu cầu ban đầu.</strong></p>
      </section>

      <section aria-labelledby="process">
        <h2 id="process">2. Xác minh và theo dõi</h2>
        <p>Người vận hành sẽ phản hồi qua email để xác nhận tiếp nhận, xác minh quyền quản lý kênh hoặc mối liên hệ của bạn với dữ liệu được yêu cầu, làm rõ phạm vi và thông báo thời gian xử lý dự kiến.</p>
        <p>Dữ liệu nhận từ YouTube được xóa trong vòng 7 ngày kể từ khi bạn yêu cầu.</p>
        <p>Sau khi xử lý, bạn sẽ nhận email xác nhận kết quả. Bạn có thể trả lời trong cùng chuỗi email để hỏi tiến độ. Không cần tạo tài khoản mới hoặc đăng nhập PostPilot để gửi yêu cầu.</p>
      </section>

      <section aria-labelledby="scope">
        <h2 id="scope">3. Phạm vi dữ liệu trong PostPilot</h2>
        <p>Tùy phạm vi yêu cầu đã xác minh, việc xử lý có thể bao gồm:</p>
        <ul>
          <li>Thông tin tài khoản, email và membership liên quan đến bạn; người vận hành sẽ xác minh phạm vi để không xóa dữ liệu workspace chung của người khác.</li>
          <li>Thông tin kênh kết nối, access token và refresh token được lưu trong ứng dụng.</li>
          <li>Bài viết, lịch đăng chưa thực hiện, lịch sử và nhật ký đăng liên quan đến kênh.</li>
          <li>Ảnh, video, thông tin tệp và các bản sao tệp do PostPilot quản lý thuộc phạm vi yêu cầu.</li>
          <li>Dữ liệu liên quan trong cảnh báo vận hành hoặc bản sao lưu, nếu có và thuộc quyền kiểm soát của người vận hành.</li>
        </ul>
        <p>Nếu một phần dữ liệu cần được lưu lại theo nghĩa vụ áp dụng, hoặc nằm trong bản sao lưu chưa thể xóa riêng ngay, người vận hành sẽ giải thích phạm vi, lý do và thời gian xử lý trong phản hồi. Trang này không phải hệ thống xóa tự động.</p>
      </section>

      <section aria-labelledby="disconnect">
        <h2 id="disconnect">4. Thu hồi quyền trên nền tảng</h2>
        <p><strong>Facebook:</strong> bạn có thể vào phần cài đặt Facebook, tìm mục <strong>Tích hợp kinh doanh (Business integrations)</strong> hoặc <strong>Ứng dụng và trang web (Apps and websites)</strong>, chọn ứng dụng Meta đã dùng để kết nối PostPilot và gỡ quyền truy cập. Tên ứng dụng trong Facebook có thể khác tên PostPilot.</p>
        <p><strong>YouTube:</strong> mở <a href="https://security.google.com/settings/security/permissions" target="_blank" rel="noopener noreferrer" className="font-medium text-blue-700 underline underline-offset-4 dark:text-blue-300">trang bảo mật của Google</a>, chọn PostPilot và gỡ quyền truy cập.</p>
        <p><strong>TikTok:</strong> trong app TikTok, mở mục quản lý quyền ứng dụng ở phần cài đặt, chọn PostPilot và gỡ quyền truy cập.</p>
        <p>Thu hồi quyền giúp ngăn ứng dụng tiếp tục sử dụng quyền được cấp. Để xóa dữ liệu đã lưu trong PostPilot, bạn vẫn cần xóa kênh hoặc gửi yêu cầu qua email theo hướng dẫn ở trên.</p>
      </section>

      <section aria-labelledby="facebook-content">
        <h2 id="facebook-content">5. Bài đã đăng trên Facebook, YouTube, TikTok và dịch vụ khác</h2>
        <p>Xóa dữ liệu trong PostPilot không xóa bài đã đăng và không ảnh hưởng đến dữ liệu do Facebook, YouTube hoặc TikTok lưu. Nếu muốn xóa các bài đó, bạn cần thực hiện trên chính nền tảng: Page hoặc công cụ quản lý của Meta, YouTube Studio, app TikTok.</p>
        <p>Dữ liệu do Meta, Google, TikTok hoặc nhà cung cấp khác lưu độc lập thuộc quy trình của nhà cung cấp đó. Người vận hành sẽ làm rõ phần dữ liệu mình có thể xử lý và hướng dẫn thêm khi cần.</p>
      </section>
    </PolicyLayout>
  );
}
