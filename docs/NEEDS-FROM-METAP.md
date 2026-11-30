# Cần gì từ metap

Ghi lại để làm sau khi metap xong P3 (bỏ `tenant_id`). Không có mục nào chặn bước 4 hiện tại.

1. **`tenant_id` trong các hàm `pkg/auth/identity` và `rolestore`.** `signup`, `platform` đang truyền id của
   tenant vào `AddMember`, `AssignRole`, `CreateSupportGrant`... Khi P3 bỏ tham số này, các lời gọi trong `signup/`,
   `platform/` và test đổi theo (đơn giản). Mong metap giữ tên hàm và thứ tự tham số còn lại.
2. **Hàm tạo workspace dùng chung.** `signup.firstAdmin` lặp lại ba bước của `internal/signin.PgStore.CreateWorkspace`
   (AddMember, EnsureBuiltinRoles, AssignRole + SetOwner). Nên có một hàm công khai trong `pkg/auth/identity` hoặc
   `rolestore` (ví dụ `identity.CreateFirstAdmin(ctx, tx, tenant, signup)`) để hai nơi không lệch nhau; `internal/` thì
   repo này không import được.
3. **`ConsumeSignup`/`CreateSignup` dùng bảng `metadata.signups`** trong DB của tenant-manager (đã có từ migration
   của metap). Khi metap xoá signup khỏi core (sau P3) thì giữ nguyên các hàm này ở `pkg/auth/identity`, hoặc chuyển
   chúng sang đây cùng bảng.
4. **Đăng nhập theo host/header.** metap `/auth/login` nhận `tenantId` trong body; sản phẩm dùng `GET /tenant/resolve`
   rồi gửi lên. Nếu muốn middleware dựng sẵn ("đặt `tenantId` từ Host nếu body không có") thì cần một điểm móc trong
   `internal/httpapi` (hiện chưa có, `Options.Routes` chỉ thêm route, không bọc route có sẵn).
5. **`app.Options.SingleDatabase` và router thứ hai.** tenant-manager phải tự dựng `tenancy.Router` cho các DB tenant
   (khác router của chính nó). Một helper `tenancy.NewRouterWithRegistry(shared, registry, store)` hoặc ghi chú trong
   tài liệu sẽ tránh việc mỗi sản phẩm tự mò.
6. **Xoá bản cũ.** Sau P3, signup, support access, owner recovery của metap (`internal/admin/support`, `owner`,
   `signin/signup.go`, bảng `metadata.signups`, `support_grants`, `owner_recoveries`) vẫn cần ở **DB của tenant**
   (grant và recovery nằm trong tenant); chỉ phần "platform admin kích hoạt xuyên tenant" (`StartSupportSession`,
   `RequestOwnerRecovery` ở `/platform/*`) và signup công khai là thứ chuyển sang repo này. Cần xác nhận trước khi xoá.
