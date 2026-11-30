# tenant-manager

Quản lý tenant cho các sản phẩm xây trên [metap](https://github.com/metap-org/metap): tenant nào tồn tại, đang ở
trạng thái nào, và **mỗi tenant luôn một database riêng**. Thiết kế nằm ở roadmap 128 trong repo `metap-docs`.

metap là base, không biết gì về nhiều tenant trong một DB. Một sản phẩm cần tenancy thật cắm registry của repo này
vào `tenancy.NewRouter`; sản phẩm không cần tenant (như waap) không dùng repo này.

## Gồm gì (bước đầu)

| Gói | Việc |
|---|---|
| `entities` | entity `tm.tenants` (tên, trạng thái `provisioning`/`active`/`suspended`/`deleted`) và action `provision` |
| `registry` | `tenancy.TenantRegistry` đọc bảng trên. Tenant lạ bị từ chối, không rơi về DB dùng chung |
| `dsn` | `secrets.Store` trả DSN của DB tenant từ một template của người vận hành. Tên DB suy ra từ id tenant, không lưu |
| `provision` | tạo và xoá DB tenant, chạy migration (platform của metap, rồi của sản phẩm) |
| `cmd/tenant-manager` | binary quản trị (một service metap, một DB) |

## Cắm vào một sản phẩm

```go
store, _ := dsn.NewStore("postgres://app:pw@db:5432/{database}?sslmode=require", nil)
router := tenancy.NewRouter(productPool, tenancy.NewRegistryCache(registry.New(managerPool)), store)
```

`managerPool` là DB của tenant-manager. Mỗi request của một tenant đi vào đúng DB `tenant_<id>` của tenant đó.

## Chạy

```bash
go run ./cmd/tenant-manager migrate up        # bảng của tenant-manager
go run ./cmd/tenant-manager                   # service
```

Biến môi trường, ngoài các biến của metap (`DATABASE_URL`, `JWKS_KEYS_DIR`, ...):

- `TENANT_ADMIN_DATABASE_URL`: role được `CREATE`/`DROP DATABASE` trên server chứa DB tenant.
- `TENANT_DSN_TEMPLATE`: chuỗi kết nối có `{database}`, ví dụ `postgres://app:pw@db/{database}`.
- `PRODUCT_NAME`, `PRODUCT_MIGRATIONS_DIR`: migration của sản phẩm mà DB mới của tenant nhận (không bắt buộc).

Tạo tenant bằng `POST /api/tm.tenants` (trạng thái `provisioning`), rồi `POST /api/tm.tenants/{id}/actions/provision`.
Action tạo DB `tenant_<id>`, migrate, và chuyển tenant sang `active`. Nếu lỗi giữa chừng, tenant vẫn `provisioning` và
action chạy lại được.

## Test

```bash
go test ./...                      # unit
go test -tags integration ./...    # cần Postgres, role được CREATE DATABASE (METAP_TEST_DATABASE_URL)
```

metap phải được checkout cạnh repo này (`../metap`).

## Chưa làm

Signup, support access, owner recovery, platform admin, và tách tenant từ header hay host lúc đăng nhập: các phần này
gắn với danh tính và thuộc P2 của roadmap 128.
