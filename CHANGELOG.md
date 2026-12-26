# Changelog

Theo [Semantic Versioning](https://semver.org/). Trước 1.0.0, một bản minor có thể làm app phải sửa theo.

## [Unreleased]

### Sửa

- `tenant-manager sleeper` không thoát nữa khi mất database: nó thử lại sau 10 giây, nên tenant đang ngủ được đánh thức ngay khi
  database trở lại.

## [0.1.0] - 2026-12-25

Bản đầu tiên có số phiên bản để nơi khác ghim. Cần metap 1.3.0.

- Registry của tenant, địa chỉ, store và database; resolver để sản phẩm hỏi.
- Đăng ký, tạm ngưng, và xoá tenant cùng dữ liệu.
- Chia tenant ra nhiều server Postgres (cell) và chuyển tenant sang cell khác.
- Database của tenant không ai dùng thì ngủ.
