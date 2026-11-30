# Cần gì từ metap (trạng thái)

Danh sách này sinh ra khi làm bước 4. Phần lớn đã xong ở metap#117.

| # | Cần | Trạng thái |
|---|---|---|
| 2 | Hàm tạo admin đầu tiên của workspace dùng chung | **Xong**: `workspace.CreateFirstAdmin` (`pkg/auth/workspace`); `signup/` dùng nó, `internal/signin` cũng vậy. |
| 4 | Đăng nhập theo host/header | **Xong** theo cách đơn giản: `/auth/login` đọc `X-Tenant-ID` khi body không có `tenantId`. Sản phẩm (hay proxy phía trước) gọi `GET /tenant/resolve` với `Host`, rồi đặt header. Không thêm middleware bọc route có sẵn. |
| 5 | Router cho các DB tenant | **Xong**: `tenancy.NewRouterForRegistry(shared, registry, secrets)`; `cmd/tenant-manager` dùng nó. |
| 1 | Giữ tên hàm khi P3 bỏ tham số tenant | Còn hiệu lực nhưng P3 đang không làm. Nếu làm, lời gọi trong `signup/`, `platform/` và test đổi theo. |
| 3 | `CreateSignup`/`ConsumeSignup` và `metadata.signups` | Giữ nguyên trong `pkg/auth/identity`; tenant-manager dùng bảng trong DB của chính nó. |
| 6 | Xoá bản cũ trong metap | **Quyết định: chưa xoá.** Grant hỗ trợ và owner recovery phải nằm trong DB của tenant, nên mã đó ở lại metap. Chỉ hai thứ là của repo này: signup công khai và platform admin kích hoạt xuyên tenant. Khi muốn gỡ `/platform/*` và `/auth/signup` khỏi metap thì làm riêng, sau khi sản phẩm đã chuyển sang repo này. |
