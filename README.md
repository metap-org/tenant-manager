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
| `cells` | chia DB tenant ra nhiều server Postgres, mỗi server là một cell: chọn cell cho tenant mới, migrate từng cell, chuyển tenant sang cell khác |
| `provision` | tạo và xoá DB tenant, chạy migration (platform của metap, rồi của sản phẩm) |
| `cmd/tenant-manager` | binary quản trị (một service metap, một DB) |
| `accounts`, `cmd/accounts` | nơi mọi người đăng nhập trước khi chọn workspace, một service với DB riêng, xem "Đăng nhập rồi mới chọn workspace" |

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
go run ./cmd/tenant-manager limit-tenant <id>          # xem hoặc đổi giới hạn của một tenant
go run ./cmd/tenant-manager move-tenant <id> <cell>    # chuyển một tenant sang cell khác, xem "Nhiều server"
go run ./cmd/tenant-manager sleeper                    # cho tenant không ai dùng đi ngủ và đánh thức, xem "Tenant không ai dùng thì ngủ"
go run ./cmd/tenant-manager index-members              # ghi lại ai là thành viên của workspace nào, xem "Đăng nhập rồi mới chọn workspace"
```

DB mới nhận migration lúc được tạo. DB đã có chỉ nhận migration mới (của metap và của sản phẩm) khi chạy
`migrate-tenants`, nên hãy chạy nó ở mỗi lần phát hành có migration, trước khi bản mới của sản phẩm khởi động. Lệnh đi qua
tenant `active` và `suspended`, không tạo DB nào, chạy lại được. Một tenant lỗi không chặn các tenant khác, nhưng lệnh kết
thúc với mã 1. `MIGRATE_TENANTS_PARALLEL`: số DB làm cùng lúc (mặc định 4).

Biến môi trường, ngoài các biến của metap (`DATABASE_URL`, `JWKS_KEYS_DIR`, ...):

- `TENANT_ADMIN_DATABASE_URL`: role được `CREATE`/`DROP DATABASE` trên server chứa DB tenant.
- `TENANT_APP_ROLE` (tuỳ chọn): role mà sản phẩm dùng để kết nối, khi nó khác role trong `TENANT_DSN_TEMPLATE`. Sau mỗi lần migrate, tenant-manager cho role này đọc/ghi dòng dữ liệu trong DB của tenant, không cho sửa bảng. `migrate-tenants` còn cho nó đọc bảng tenant và đặt/huỷ lịch xoá, để `registry` và `lifecycle.Service` của sản phẩm chạy được mà không thấy tài khoản hay signup. Trên **mỗi** server cần hai role có sẵn, không cần superuser:

  ```sql
  CREATE ROLE owner LOGIN CREATEDB PASSWORD '…';  -- tenant-manager: DATABASE_URL, TENANT_ADMIN_DATABASE_URL, TENANT_DSN_TEMPLATE
  CREATE ROLE app LOGIN PASSWORD '…';             -- sản phẩm, TENANT_APP_ROLE=app
  GRANT app TO owner;                             -- để đóng kết nối của sản phẩm khi xoá hoặc chuyển DB
  ```
- `TENANT_DSN_TEMPLATE`: chuỗi kết nối có `{database}`, ví dụ `postgres://app:pw@db/{database}`.
- `TENANT_CELLS`, `TENANT_NEW_CELLS`: xem "Nhiều server" (không bắt buộc).
- `TENANT_BASE_DOMAIN`: domain chứa địa chỉ workspace, ví dụ `app.example.com`. Có nó thì signup bắt buộc `address` (3-40 ký tự `a-z0-9-`, không phải từ dành riêng như `www`, `admin`) và workspace `acme` trả lời ở `acme.app.example.com`. Để trống thì signup không đặt hostname.
- `AUDIT_KEEP_MONTHS`: số tháng nhật ký (audit trail của metap) ở lại database của mỗi tenant (mặc định 0 = giữ hết). Mỗi ngày một lần, tenant-manager tạo sẵn bảng nhật ký cho ba tháng tới, vì sản phẩm dùng `TENANT_APP_ROLE` không tạo được bảng, rồi bỏ những tháng cũ hơn mà sản phẩm **đã ghi trọn vào kho file** bằng `audit.Archive`. Tháng chưa nằm trong kho không bao giờ bị bỏ (`cells.KeepHistory`).
- `LIFECYCLE_SECRET`: bí mật dùng chung cho `/lifecycle/*` (để trống thì không phục vụ). `TENANT_PURGE_INTERVAL_SECONDS`: chu kỳ đánh dấu `deleted` cho tenant quá hạn xoá (mặc định 3600, 0 = tắt). `TENANT_DROP_AFTER_SECONDS`: bật xoá DB của tenant đã `deleted` được ít nhất chừng này giây (mặc định 0 = **tắt**).
- `PRODUCT_NAME`, `PRODUCT_MIGRATIONS_DIR`: migration của sản phẩm mà DB mới của tenant nhận (không bắt buộc).

Tạo tenant bằng `POST /api/tm.tenants` (trạng thái `provisioning`), rồi `POST /api/tm.tenants/{id}/actions/provision`.
Action tạo DB `tenant_<id>`, migrate, và chuyển tenant sang `active`. Nếu lỗi giữa chừng, tenant vẫn `provisioning` và
action chạy lại được.

## Nhiều server (cell)

Không đặt gì thì mọi DB tenant nằm trên một server, là cell `default`. Thêm server `b`:

| Biến | Ý nghĩa |
|---|---|
| `TENANT_CELLS=b` | tên các cell khác, 1-20 ký tự `a-z0-9`. Thứ tự này cũng là thứ tự `migrate-tenants` đi; `default` đi cuối nếu không ghi ra |
| `TENANT_DSN_TEMPLATE_B`, `TENANT_ADMIN_DATABASE_URL_B` | hai chuỗi kết nối của cell `b` |
| `TENANT_NEW_CELLS=default,b` | cell nhận tenant mới, cell nào ít tenant nhất thì được chọn. Mặc định chỉ `default`, nên cell dành riêng cho một khách không tự nhận ai |

Sản phẩm chỉ cần `TENANT_CELLS` và template của từng cell: `store, err := dsn.FromEnv(nil)`. Đặt cell mới cho sản phẩm
**trước**, rồi mới cho tenant-manager; nếu không, sản phẩm từ chối tenant ở cell nó chưa biết. Một server hỏng chỉ chặn tenant
của nó.

`migrate-tenants` xong một cell mới sang cell sau, và dừng ở cell có lỗi. Đặt một cell thử lên đầu `TENANT_CELLS` thì migration
hỏng không lan ra các cell khác.

**Chuyển một tenant:** `move-tenant <id> b`, cần `pg_dump` và `pg_restore` không cũ hơn server nguồn và không mới hơn server đích.

1. Tenant trả 503 (`migrating`). Lệnh chờ 35 giây, vì sản phẩm nhớ câu trả lời của registry trong 30 giây.
2. DB cũ bị khoá ghi và mọi kết nối bị cắt, nên một dịch vụ chưa biết tin cũng không ghi thêm được.
3. Chép sang cell mới, rồi so số bảng và số dòng.
4. Dòng tenant trỏ sang cell mới. Sản phẩm biết sau tối đa 30 giây.
5. DB cũ đổi tên thành `moved_<id>_<giờ>`. Nó vẫn còn dữ liệu của tenant: vòng quét của `TENANT_DROP_AFTER_SECONDS` xoá nó
   sau chừng đó giây, còn khi không bật thì người vận hành tự xoá.

Lỗi trước bước 4 thì tenant mở lại ở cell cũ như chưa có gì. Tiến trình chết giữa chừng thì tenant vẫn đóng, đến khi chạy lại
đúng lệnh đó hoặc `move-tenant <id> --cancel`. Tên DB vẫn suy ra từ id; dòng tenant chỉ chọn một trong các server người vận
hành đã khai báo.

### Mỗi cell có tiến trình riêng

Mặc định mọi pod của sản phẩm phục vụ mọi tenant ở mọi cell. Khi có rất nhiều tenant thì mỗi cell nên có pod, worker, hàng đợi riêng:

| Phần | Việc của nó |
|---|---|
| `registry.New(pool).InCell("b")` | `List` chỉ trả tenant của cell `b`, `Get` từ chối tenant khác bằng `ErrElsewhere`. metap có `tenancy.PartialRegistry` thì trả 421 cho các tenant đó |
| `dsn.NewOneCellStore("b", template, nil)` | chỉ biết server của cell `b` |
| `TENANT_JOBS_DATABASE=<db>` | tên DB riêng của sản phẩm trong mỗi cell, nếu có hàng đợi của metap. `move-tenant` mang theo những việc chưa xong. Cần khi mỗi cell có hàng đợi riêng, không đặt khi dùng chung |

Một proxy đứng trước các cell do sản phẩm tự có, vì nó phải chịu mọi request. Nó tìm tenant theo phiên đăng nhập, `X-Tenant-ID` rồi `Host`, hỏi cell của tenant trong `tm.tm_tenants`, và khi cell trả 421 kèm `X-Tenant-Elsewhere` thì hỏi lại rồi gửi lại một lần. Bản đang dùng là [`nextgen-gateway`](https://github.com/tuannm99/podzone/tree/master/nextgen-gateway) của podzone, viết bằng Rust; bản Go trước đây nằm ở repo này đã bỏ, vì mỗi request tốn CPU gấp hơn hai lần. Tenant vừa chuyển cell có thể nhận 503 tới 30 giây, vì cell mới còn nhớ câu trả lời cũ.

## Tenant không ai dùng thì ngủ

Mỗi tenant là một database, và database không ai dùng vẫn chiếm đĩa, vẫn phải migrate, vẫn bị mọi việc chạy nền ghé qua.
`tenant-manager sleeper` là một tiến trình riêng, chạy cạnh dịch vụ (một bản là đủ), làm hai việc:

- **Cho ngủ**, mỗi giờ một lần: tenant `active` mà `TENANT_SLEEP_AFTER_DAYS` ngày không có phiên đăng nhập, API key, thay đổi hay sự kiện
  nào thì đóng lại, chờ 35 giây như `move-tenant`, `pg_dump` vào kho file của tenant, đọc lại để so mã băm, rồi mới xoá database. Còn việc
  hay sự kiện chưa xử lý, hoặc database lớn hơn `TENANT_SLEEP_MAX_MB`, thì không ngủ.
- **Đánh thức:** request đầu tiên cần tới database gọi `registry.Wake` và đợi (metap có `tenancy.TenantWaker`, tối đa 20 giây, quá thì trả
  503 và lần sau thử lại). `sleeper` phục hồi database, chạy migration của bản hiện tại rồi mở tenant.

Cột `sleep` của tenant nói nó đang ở đâu: trống, `closing`, `asleep`, `waking`. Tiến trình chết ở bước nào cũng chạy tiếp được.
Tenant đang ngủ không nằm trong `registry.List`, nên việc chạy nền và `migrate-tenants` bỏ qua nó. Muốn chuyển cell thì đánh thức trước.

- Sản phẩm phải dùng `registry` của bản này. Bản cũ hơn sẽ mở một database không còn. Muốn quay về bản cũ thì
  `tenant-manager wake-tenant <id>` từng tenant có `sleep` khác trống.
- Đặt `INTERNAL_PORT` thì `sleeper` có `/metrics` ở cổng đó: `tenant_manager_tenants_slept_total`, `tenant_manager_wake_duration_seconds`,
  `tenant_manager_wakes_failed_total`, `tenant_manager_sleep_rounds_failed_total`, `tenant_manager_sleep_round_timestamp_seconds`.
- `sleeper` cần `pg_dump` và `pg_restore` **đúng bản lớn** của server, và kho file của sản phẩm (`S3_BUCKET`, `S3_ENDPOINT`, `S3_REGION`,
  `S3_ACCESS_KEY`, `S3_SECRET_KEY`). `TENANT_SLEEP_AFTER_DAYS` mặc định 0 là không cho ai ngủ, nhưng vẫn đánh thức.
- Bản sao lưu database hằng ngày không có tenant đang ngủ: hãy sao lưu cả kho file.

## Giới hạn riêng cho một tenant

Sản phẩm đặt mức chung cho mọi tenant. Khách nào cần mức khác thì ghi ở đây, trong `tm.tenants.limits`:

```bash
tenant-manager limit-tenant <id>                              # xem
tenant-manager limit-tenant <id> requestsPerSecond=200 stores=100
tenant-manager limit-tenant <id> stores=                      # về mức chung
```

0 là không giới hạn. Sản phẩm biết sau tối đa 30 giây. metap đọc `requestsPerSecond` (cần bản metap có `tenancy.TenantLimits`);
các tên khác do sản phẩm quy định, nên tên viết sai không báo lỗi mà chỉ không có tác dụng. Chỉ lệnh này đổi được: API không ghi
được trường `limits`, và role của sản phẩm chỉ được đọc nó.

## Test

```bash
go test ./...                      # unit
go test -tags integration ./...    # cần hai server Postgres, role được CREATE DATABASE (METAP_TEST_DATABASE_URL,
                                   # TEST_SECOND_DATABASE_URL), cùng pg_dump và pg_restore
```

metap được ghim bằng `require github.com/metap-org/metap` trong `go.mod` (hiện là một commit đã merge sau `v1.7.0`, vì `accounts` cần `app.Options.AccountsFor`; bản metap kế tiếp ra thì ghim lại bản đó), không cần checkout cạnh repo. Để thử một thay đổi trải qua cả hai repo, dùng `go.work` cục bộ (không commit): `go work init . ../metap` — Go sẽ dùng mã ở `../metap` thay cho bản đã ghim. Nâng phiên bản: `go get github.com/metap-org/metap@vX.Y.Z && go mod tidy`.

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

## Đăng nhập rồi mới chọn workspace

`cmd/accounts` là service nơi mỗi người có **một** tài khoản cho mọi workspace. Địa chỉ của nó là địa chỉ gốc, ví dụ
`https://app.example.com`, còn workspace ở `https://acme.app.example.com`. Người dùng đăng nhập ở đó (mật khẩu, Google,
passkey, mã xác thực: đều của metap), thấy các workspace của mình, bấm vào một cái thì sang workspace đó và đã đăng nhập.

- Workspace vẫn quyết định ai được vào: nó đổi mã lấy email đã chứng minh, rồi tìm **thành viên của chính nó**. Service
  accounts chỉ nói người này là ai.
- Route riêng: `POST /auth/signup` (gửi link mở tài khoản; câu trả lời giống nhau dù email đã có tài khoản hay chưa, tối đa 3
  mail mỗi giờ cho một địa chỉ), `GET /me/account`, `GET /me/workspaces`, `POST /me/workspaces` (tối đa 5 workspace mới trong 24
  giờ cho một người).
- Danh sách lấy từ bảng `tm.tm_memberships` ở DB của tenant-manager. Workspace tự báo thành viên của nó sau mỗi thay đổi và
  mỗi đêm (`tenancy.MemberDirectory` của metap, `lifecycle.Client` và `lifecycle.Service` đều có). Bảng này chỉ để hiện danh
  sách, không mở cửa nào. Workspace có từ trước thì chạy `tenant-manager index-members` một lần.
- Route `/lifecycle/tenants/{id}/members` và `/lifecycle/workspaces` nằm sau `LIFECYCLE_SECRET` như các route cũ.

```bash
go run ./cmd/accounts migrate up
PUBLIC_APP_URL=https://app.example.com ACCOUNTS_CLIENT_SECRET=... TENANT_MANAGER_URL=http://tenant-manager:3000 \
LIFECYCLE_SECRET=... JWKS_KEYS_DIR=/keys ACCOUNTS_PRODUCT_NAME=Podzone go run ./cmd/accounts
```

Mọi bản chạy song song dùng chung `JWKS_KEYS_DIR`. Đăng nhập bằng Google cần thêm `GOOGLE_CLIENT_ID` và
`GOOGLE_CLIENT_SECRET`, địa chỉ quay về là `https://app.example.com/auth/with/google/callback`. Phía sản phẩm đặt
`ACCOUNTS_URL`, `ACCOUNTS_INTERNAL_URL` và cùng `ACCOUNTS_CLIENT_SECRET`, xem CHANGELOG của metap.

## Đăng nhập theo Host

`resolve.Middleware(resolve.New(pool))` bọc handler của sản phẩm: yêu cầu dưới `/auth/login` không có `X-Tenant-ID` được gắn
id tenant mà Host trỏ tới, nên `/auth/login` của sản phẩm tìm đúng tenant mà client không phải gọi `/tenant/resolve` trước.
Header client đã gửi được giữ nguyên; Host lạ đi qua không đổi (sản phẩm từ chối vì không có tenant, không bao giờ rơi về mặc định).

## Chưa làm

- Hết hạn tự động của phiên support khi grant bị thu hồi.
- Xem `docs/NEEDS-FROM-METAP.md` cho những gì cần metap thay đổi.

## Xoá workspace từ dịch vụ của tenant

Owner của một workspace xin xoá qua `POST /admin/workspace/deletion` của dịch vụ sản phẩm; dịch vụ đó gọi tenant-manager:

```go
app.Options{
    Registry:  registry.New(managerPool),
    Lifecycle: &lifecycle.Client{BaseURL: "http://tenant-manager:3000", Secret: os.Getenv("LIFECYCLE_SECRET")},
}
```

tenant-manager chuyển tenant sang `suspended` và hẹn `deletionEffectiveAt`; link huỷ trong email dùng được đến lúc đó, sau đó vòng quét đánh dấu `deleted`. Owner mất link thì platform admin gọi action `cancelDeletion` của tenant. DB chỉ bị xoá khi người vận hành bật `TENANT_DROP_AFTER_SECONDS`: cùng vòng quét gọi `provision.Drop` cho tenant `deleted` quá thời gian đó, gồm cả DB một signup lỗi để lại; DB không có dòng tenant, hoặc tenant ở trạng thái khác, không bao giờ bị đụng tới. Không bật thì DB ở nguyên và `provision.Drop` là việc của người vận hành. File của tenant nằm trong kho của sản phẩm nên tenant-manager không xoá được. Sản phẩm tự chạy vòng quét, với cùng quy tắc và cùng thời gian chờ:

```go
manager := &lifecycle.Service{Pool: managerPool}
go manager.RunRemoveFiles(ctx, files, dropAfter, time.Hour) // files: storage.TenantRemover của metap, ví dụ s3store
```

Bí mật dùng chung là niềm tin giữa các backend của người vận hành (chúng đã truy cập được DB của mọi tenant); admin của tenant không bao giờ thấy nó.
