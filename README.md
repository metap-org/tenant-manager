# tenant-manager

Quản lý tenant cho các sản phẩm xây trên [metap](https://github.com/metap-org/metap): tenant nào tồn tại, đang ở
trạng thái nào, và **mỗi tenant luôn một database riêng**. Thiết kế nằm ở roadmap 128 trong repo `metap-docs`.

metap là base, không biết gì về nhiều tenant trong một DB. Một sản phẩm cần tenancy thật cắm registry của repo này
vào `tenancy.NewRouter`; sản phẩm không cần tenant (như waap) không dùng repo này.

## Gồm gì (bước đầu)

| Gói | Việc |
|---|---|
| `entities` | entity `tm.tenants` (tên, trạng thái `provisioning`/`active`/`suspended`/`deleted`) và action `provision` |
| `entities/submit` | import gói này thì entity mới được đăng ký; chỉ binary `tenant-manager` import. Sản phẩm import `registry`, `resolve`, `lifecycle` mà không bị thêm bảng hay API `tm.*` |
| `registry` | `tenancy.TenantRegistry` đọc bảng trên. Tenant lạ bị từ chối, không rơi về DB dùng chung. Có thêm `List` (`tenancy.TenantLister`: tenant `active` và `suspended`, bỏ `provisioning`/`deleted` vì chưa có hoặc không còn DB), nên `BOOTSTRAP_TENANT_IDS=all` và audit drain của sản phẩm tự duyệt hết tenant |
| `dsn` | `secrets.Store` trả DSN của DB tenant từ một template của người vận hành. Tên DB suy ra từ id tenant, không lưu |
| `lifecycle` | phần workspace mà dịch vụ của tenant hỏi tenant-manager: lên lịch/huỷ xoá, tên, hostname (`tenancy.WorkspaceLifecycle`); `Handler` phục vụ qua `/lifecycle/*`, `Client` để sản phẩm cắm vào `app.Options.Lifecycle`; quét tenant quá hạn xoá |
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
go run ./cmd/tenant-manager migrate-tenants   # đưa DB của mọi tenant đã có lên migration của bản này
```

DB mới nhận migration lúc được tạo. DB đã có chỉ nhận migration mới (của metap và của sản phẩm) khi chạy
`migrate-tenants`, nên hãy chạy nó ở mỗi lần phát hành có migration, trước khi bản mới của sản phẩm khởi động. Lệnh đi qua
tenant `active` và `suspended`, không tạo DB nào, chạy lại được. Một tenant lỗi không chặn các tenant khác, nhưng lệnh kết
thúc với mã 1. `MIGRATE_TENANTS_PARALLEL`: số DB làm cùng lúc (mặc định 4).

Biến môi trường, ngoài các biến của metap (`DATABASE_URL`, `JWKS_KEYS_DIR`, ...):

- `TENANT_ADMIN_DATABASE_URL`: role được `CREATE`/`DROP DATABASE` trên server chứa DB tenant.
- `TENANT_DSN_TEMPLATE`: chuỗi kết nối có `{database}`, ví dụ `postgres://app:pw@db/{database}`.
- `TENANT_BASE_DOMAIN`: domain chứa địa chỉ workspace, ví dụ `app.example.com`. Có nó thì signup bắt buộc `address` (3-40 ký tự `a-z0-9-`, không phải từ dành riêng như `www`, `admin`) và workspace `acme` trả lời ở `acme.app.example.com`. Để trống thì signup không đặt hostname.
- `LIFECYCLE_SECRET`: bí mật dùng chung cho `/lifecycle/*` (để trống thì không phục vụ). `TENANT_PURGE_INTERVAL_SECONDS`: chu kỳ đánh dấu `deleted` cho tenant quá hạn xoá (mặc định 3600, 0 = tắt). `TENANT_DROP_AFTER_SECONDS`: bật xoá DB của tenant đã `deleted` được ít nhất chừng này giây (mặc định 0 = **tắt**).
- `PRODUCT_NAME`, `PRODUCT_MIGRATIONS_DIR`: migration của sản phẩm mà DB mới của tenant nhận (không bắt buộc).

Tạo tenant bằng `POST /api/tm.tenants` (trạng thái `provisioning`), rồi `POST /api/tm.tenants/{id}/actions/provision`.
Action tạo DB `tenant_<id>`, migrate, và chuyển tenant sang `active`. Nếu lỗi giữa chừng, tenant vẫn `provisioning` và
action chạy lại được.

## Test

```bash
go test ./...                      # unit
go test -tags integration ./...    # cần Postgres, role được CREATE DATABASE (METAP_TEST_DATABASE_URL)
```

metap được ghim bằng `require github.com/metap-org/metap` trong `go.mod` (hiện `v1.0.0`), không cần checkout cạnh repo. Để thử một thay đổi trải qua cả hai repo, dùng `go.work` cục bộ (không commit): `go work init . ../metap` — Go sẽ dùng mã ở `../metap` thay cho bản đã ghim. Nâng phiên bản: `go get github.com/metap-org/metap@vX.Y.Z && go mod tidy`.

## Signup, resolve tenant, platform admin (bước 4 của roadmap 128)

Những việc cần làm **ngoài** DB của tenant nằm ở đây. Hiệu ứng thật (tài khoản, grant, owner) vẫn nằm trong DB của
tenant, qua pool `tenancy.Router.PoolFor` của chính tenant đó; không bao giờ chạm tenant khác.

| Gói / file | Việc |
|---|---|
| `signup` | `POST /signup/request` (202, không lộ email đã có hay chưa; địa chỉ workspace đã có người dùng thì 409, vì ai mở địa chỉ đó cũng thấy) và `POST /signup/verify`. Xác nhận link: tạo dòng `tm.tenants`, tạo DB `tenant_<id>`, kích hoạt, rồi tạo tài khoản admin đầu tiên **trong DB của tenant** (role `admin`, là owner). Lỗi giữa chừng: tenant bị đánh dấu `deleted` (tên được trả lại), link được đặt lại để thử lại; DB đã tạo dở không bị tự xoá |
| `resolve` | `GET /tenant/resolve`: tìm tenant từ header `X-Tenant-ID` (ưu tiên) hoặc `Host` (cột `hostname` của tenant). Chỉ tenant `active` resolve được; lạ hoặc không hoạt động thì 404, không bao giờ rơi về mặc định. Đây là gợi ý định tuyến, không phải quyền: đăng nhập vẫn cần mật khẩu của tài khoản trong DB tenant đó |
| `platform` + `platformactions.go` | action trên `tm.tenants` dành cho `platform_admin`: `startSupportSession` (service account `Support: <email>` + API key, theo grant tenant admin đã cấp, tối đa 8 giờ), `requestOwnerRecovery`, `completeOwnerRecovery` (sau 72 giờ), `cancelOwnerRecovery`. Tenant không `active` bị từ chối (409) |
| `entities/ledger.go` | `tm.support_sessions`, `tm.owner_recoveries`: sổ của nền tảng về những gì platform admin đã làm trong tenant, chỉ do action ghi |
| `bootstrap` | role `platform_admin` và quyền của nó trên `tm.*` |

Platform admin là **tài khoản trong DB của chính tenant-manager** (tenant `00000000-...`), có role `platform_admin`; tạo tài
khoản đầu tiên bằng `BOOTSTRAP_FILE` như mọi service metap. Tenant admin cấp/thu hồi support grant và huỷ owner recovery
ngay trong tenant của mình (đã có sẵn ở metap), nên không lặp lại ở đây.

## Đăng nhập theo Host

`resolve.Middleware(resolve.New(pool))` bọc handler của sản phẩm: yêu cầu dưới `/auth/login` không có `X-Tenant-ID` được gắn
id tenant mà Host trỏ tới, nên `/auth/login` của sản phẩm tìm đúng tenant mà client không phải gọi `/tenant/resolve` trước.
Header client đã gửi được giữ nguyên; Host lạ đi qua không đổi (sản phẩm từ chối vì không có tenant, không bao giờ rơi về mặc định).

## Chưa làm

- Hết hạn tự động của phiên support khi grant bị thu hồi.
- Xem `docs/NEEDS-FROM-METAP.md` cho những gì cần metap thay đổi.

## Xoá workspace từ dịch vụ của tenant

Owner của một workspace xin xoá qua `/admin/owner/delete` của dịch vụ sản phẩm; dịch vụ đó gọi tenant-manager:

```go
app.Options{
    Registry:  registry.New(managerPool),
    Lifecycle: &lifecycle.Client{BaseURL: "http://tenant-manager:3000", Secret: os.Getenv("LIFECYCLE_SECRET")},
}
```

tenant-manager chuyển tenant sang `suspended` và hẹn `deletionEffectiveAt`; link huỷ trong email dùng được đến lúc đó, sau đó vòng quét đánh dấu `deleted`. DB chỉ bị xoá khi người vận hành bật `TENANT_DROP_AFTER_SECONDS`: cùng vòng quét gọi `provision.Drop` cho tenant `deleted` quá thời gian đó, gồm cả DB một signup lỗi để lại; DB không có dòng tenant, hoặc tenant ở trạng thái khác, không bao giờ bị đụng tới. Không bật thì DB ở nguyên và `provision.Drop` là việc của người vận hành. Bí mật dùng chung là niềm tin giữa các backend của người vận hành (chúng đã truy cập được DB của mọi tenant); admin của tenant không bao giờ thấy nó.
