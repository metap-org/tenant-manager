# Changelog

Theo [Semantic Versioning](https://semver.org/). Trước 1.0.0, một bản minor có thể làm app phải sửa theo.

## [Unreleased]

### Thêm

- `cmd/accounts`: service nơi mọi người đăng nhập **trước**, rồi mới chọn workspace. Một tài khoản cho mọi workspace, có đăng
  ký bằng email, danh sách workspace và tạo workspace mới. Cần DB riêng.
- `lifecycle`: `ReportMembers`, `WorkspacesOf` và `Make` ở cả `Service` lẫn `Client`; route `PUT /lifecycle/tenants/{id}/members`,
  `GET` và `POST /lifecycle/workspaces`.
- `tenant-manager index-members`: lập danh sách thành viên của các workspace có từ trước. Chạy một lần sau `migrate up`.
- `signup.Service.Make`: tạo workspace cho người đã đăng nhập, chủ của nó không có mật khẩu trong đó.
- `cmd/accounts` biết hỏi lại "có đúng là bạn không" trước khi xoá workspace: cần metap từ `cec6c13` (metap #256).
- `cmd/accounts` chịu được nhiều người đăng nhập cùng lúc: cần metap từ `0470426` (metap #258), bản trước đó hết bộ nhớ khi 20
  người vào cùng lúc với 256 MB.
- Ghim metap `v1.8.0`, bản đầu tiên có đủ những gì hai mục trên cần. Bản này cũng giới hạn thư mời của admin một phạm vi
  (`INVITES_PER_ADMIN`, `INVITES_PER_ADDRESS`).
- Migration `0008_memberships` (ba bảng mới). `registry.Grant` cho role của sản phẩm ghi hai bảng thành viên, nên chạy lại
  `migrate-tenants` nếu dùng `TENANT_APP_ROLE`.

- `tenant-manager sleeper` có `/metrics`, `/health` và `/ready` ở cổng `INTERNAL_PORT` (không đặt thì như cũ, không mở cổng nào):
  bao nhiêu tenant đã ngủ, thức dậy mất bao lâu, bao nhiêu lần hỏng, vòng dọn cuối cùng lúc nào.

### Sửa

- `tenant-manager index-members` tính cả workspace đang tạm đóng. Trước đây, mở lại một workspace như vậy thì thành viên của nó
  không thấy nó trong danh sách cho tới đêm.
- `tenant-manager sleeper` không thoát nữa khi mất database: nó thử lại sau 10 giây, nên tenant đang ngủ được đánh thức ngay khi
  database trở lại.

## [0.1.0] - 2026-12-25

Bản đầu tiên có số phiên bản để nơi khác ghim. Cần metap 1.3.0.

- Registry của tenant, địa chỉ, store và database; resolver để sản phẩm hỏi.
- Đăng ký, tạm ngưng, và xoá tenant cùng dữ liệu.
- Chia tenant ra nhiều server Postgres (cell) và chuyển tenant sang cell khác.
- Database của tenant không ai dùng thì ngủ.
