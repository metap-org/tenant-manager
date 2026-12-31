//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/metap-org/metap/pkg/app"
	"github.com/metap-org/metap/pkg/auth/identity"
	"github.com/metap-org/metap/pkg/auth/jwks"
	"github.com/metap-org/metap/pkg/auth/mail"
	dbmigrate "github.com/metap-org/metap/pkg/db/migrate"
	"github.com/metap-org/metap/pkg/kit/httpx"
	"github.com/metap-org/metap/pkg/testkit"
	"github.com/metap-org/metap/pkg/web"

	"github.com/metap-org/tenant-manager/accounts"
	"github.com/metap-org/tenant-manager/entities"
	"github.com/metap-org/tenant-manager/lifecycle"
	"github.com/metap-org/tenant-manager/migrations"
)

const password = "Right-Horse-Battery-9!"

type world struct {
	url      string
	db       *pgxpool.Pool
	manager  *lifecycle.Service
	mails    chan string
	tenants  *pgxpool.Pool
	upstream *httptest.Server
}

// boot runs the real wiring (options()) with a tenant-manager behind it that has the list only.
func boot(t *testing.T) *world {
	t.Helper()
	ctx := t.Context()
	tenants := testkit.NewPostgres(t)
	_, err := dbmigrate.Product{Name: "tenant-manager", FS: migrations.FS}.Up(ctx, tenants)
	require.NoError(t, err)
	w := &world{
		tenants: tenants,
		manager: &lifecycle.Service{Pool: tenants},
		mails:   make(chan string, 20),
	}
	w.manager.Maker = maker{w.manager}
	w.upstream = httptest.NewServer(
		http.StripPrefix("/lifecycle", lifecycle.Handler(w.manager, "secret")),
	)
	t.Cleanup(w.upstream.Close)

	database := testkit.NewDatabaseURL(t)
	w.db, err = pgxpool.New(ctx, database)
	require.NoError(t, err)
	t.Cleanup(w.db.Close)
	keys := t.TempDir()
	_, err = jwks.GenerateKeyFile(keys, "k1")
	require.NoError(t, err)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	w.url = fmt.Sprintf("http://127.0.0.1:%d", port)
	for name, value := range map[string]string{
		"DATABASE_URL": database, "RABBITMQ_URL": "amqp://guest:guest@127.0.0.1:1", "JWKS_KEYS_DIR": keys,
		"COOKIE_SECURE": "false", "HOST": "127.0.0.1", "PORT": fmt.Sprint(port), "PUBLIC_APP_URL": w.url,
		"ACCOUNTS_CLIENT_SECRET": "shared", "TENANT_MANAGER_URL": w.upstream.URL, "LIFECYCLE_SECRET": "secret",
		"ACCOUNTS_PRODUCT_NAME": "Podzone",
	} {
		t.Setenv(name, value)
	}
	opts, err := options()
	require.NoError(t, err)
	opts.Configure = func(state *web.State) error {
		cfg := mail.Config{
			Host:      "mail",
			Port:      25,
			From:      "no-reply@app.example.com",
			PublicURL: w.url,
		}
		state.Mailer = mail.New(cfg).
			WithSender(func(_ context.Context, _ mail.Config, _ string, msg []byte) error {
				w.mails <- string(msg)
				return nil
			})
		return nil
	}
	running, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(running, opts) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
		}
	})
	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			require.NoError(t, err, "the service stopped while booting")
		default:
		}
		res, err := http.Get(w.url + "/health")
		if err != nil {
			return false
		}
		_ = res.Body.Close()
		return res.StatusCode == http.StatusOK
	}, 30*time.Second, 50*time.Millisecond)
	return w
}

// maker makes a tenant without a database.
type maker struct{ s *lifecycle.Service }

func (m maker) Make(ctx context.Context, in lifecycle.NewWorkspace) (*lifecycle.Workspace, error) {
	out := &lifecycle.Workspace{
		TenantID: uuid.New(),
		Name:     in.Name,
		Hostname: in.Address + ".app.example.com",
		State:    "active",
	}
	_, err := m.s.Pool.Exec(
		ctx,
		fmt.Sprintf(`INSERT INTO %s (id, name, state, hostname) VALUES ($1, $2, 'active', $3)`,
			entities.TableName),
		out.TenantID,
		out.Name,
		out.Hostname,
	)
	if err != nil {
		return nil, err
	}
	return out, m.s.ReportMembers(
		ctx,
		out.TenantID,
		time.Now(),
		map[string]string{in.Email: "active"},
	)
}

type browser struct {
	*http.Client
	at string
}

func (w *world) browser(t *testing.T) *browser {
	t.Helper()
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	return &browser{at: w.url, Client: &http.Client{
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (b *browser) call(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequest(method, b.at+path, bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	for _, c := range b.Jar.Cookies(req.URL) {
		if c.Name == httpx.CSRFCookieName {
			req.Header.Set(httpx.CSRFHeaderName, c.Value)
		}
	}
	res, err := b.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func (w *world) mail(t *testing.T) string {
	t.Helper()
	select {
	case m := <-w.mails:
		return m
	case <-time.After(10 * time.Second):
		require.Fail(t, "no mail came")
		return ""
	}
}

var link = regexp.MustCompile(`/signup/verify\?token=(\S+)`)

func TestSigningUpAndMakingAWorkspace(t *testing.T) {
	w := boot(t)
	b := w.browser(t)
	signUp := func() {
		status, _ := b.call(t, "POST", "/auth/signup", map[string]string{"email": "Mai@Shop.vn"})
		require.Equal(t, http.StatusAccepted, status)
	}
	signUp()
	first := w.mail(t)
	found := link.FindStringSubmatch(first)
	require.Len(t, found, 2, "%s", first)
	token, err := url.QueryUnescape(found[1])
	require.NoError(t, err)
	status, _ := b.call(t, "GET", "/me/workspaces", nil)
	assert.Equal(t, http.StatusUnauthorized, status)
	status, out := b.call(t, "POST", "/auth/invitations/accept",
		map[string]string{"token": token, "password": password, "displayName": "Mai"})
	require.Equal(t, http.StatusOK, status, out)

	status, out = b.call(t, "GET", "/me/account", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(
		t,
		map[string]any{"email": "mai@shop.vn", "name": "Mai", "providers": []any{}},
		out["data"],
	)
	status, out = b.call(t, "GET", "/me/workspaces", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Empty(t, out["data"])
	status, out = b.call(
		t,
		"POST",
		"/me/workspaces",
		map[string]string{"name": "Shop", "address": "shop"},
	)
	require.Equal(t, http.StatusCreated, status, out)
	made := out["data"].(map[string]any)
	assert.Contains(t, made["url"], "http://shop.app.example.com:")
	status, out = b.call(t, "GET", "/me/workspaces", nil)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, []any{made}, out["data"])

	// Once more: the same answer, and the mail says that there is an account.
	signUp()
	again := w.mail(t)
	assert.Contains(t, again, "there is one already")
	assert.NotContains(t, again, "token=")

	// The accounts service sends a code to that workspace, and to no other address.
	authorize := func(host string) int {
		_, port, _ := net.SplitHostPort(strings.TrimPrefix(w.url, "http://"))
		q := url.Values{
			"response_type": {
				"code",
			},
			"client_id":             {"workspaces"},
			"scope":                 {"openid email"},
			"state":                 {"s"},
			"nonce":                 {"n"},
			"code_challenge":        {"c"},
			"code_challenge_method": {"S256"},
			"redirect_uri": {
				"http://" + host + ":" + port + "/auth/with/accounts/callback",
			},
		}
		status, _ := b.call(t, "GET", "/oauth/authorize?"+q.Encode(), nil)
		return status
	}
	assert.Equal(t, http.StatusFound, authorize("shop.app.example.com"))
	assert.Equal(t, http.StatusBadRequest, authorize("other.app.example.com"))

	w.upstream.Close()
	status, out = b.call(t, "GET", "/me/workspaces", nil)
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Equal(t, "workspaces_unavailable", out["error"].(map[string]any)["code"])
}

func TestNobodySeesTheOtherAccounts(t *testing.T) {
	w := boot(t)
	for _, email := range []string{"mai@shop.vn", "lan@shop.vn"} {
		_, _, err := identity.AddMember(t.Context(), w.db,
			identity.NewMember{TenantID: accounts.Tenant, Email: email, Password: password})
		require.NoError(t, err)
	}
	b := w.browser(t)
	status, _ := b.call(
		t,
		"POST",
		"/auth/login",
		map[string]string{"email": "mai@shop.vn", "password": password},
	)
	require.Equal(t, http.StatusOK, status)
	_, out := b.call(t, "GET", "/tenant-users", nil)
	raw, err := json.Marshal(out)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "lan@shop.vn")
	for _, path := range []string{"/admin/users", "/admin/members", "/admin/audit/export", "/admin/oauth/clients"} {
		status, _ := b.call(t, "GET", path, nil)
		assert.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, status, path)
	}
}

func TestOneAddressGetsFewMails(t *testing.T) {
	w := boot(t)
	b := w.browser(t)
	for range 5 {
		status, _ := b.call(t, "POST", "/auth/signup", map[string]string{"email": "mai@shop.vn"})
		require.Equal(t, http.StatusAccepted, status)
	}
	require.Eventually(
		t,
		func() bool { return len(w.mails) == 3 },
		10*time.Second,
		20*time.Millisecond,
	)
	time.Sleep(300 * time.Millisecond)
	assert.Len(t, w.mails, 3)
}
