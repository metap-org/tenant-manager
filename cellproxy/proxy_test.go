package cellproxy

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type tenants struct {
	host  map[string]uuid.UUID
	cell  map[uuid.UUID]string
	down  bool
	asked atomic.Int64
}

func (t *tenants) TenantForHostname(_ context.Context, host string) (uuid.UUID, bool, error) {
	if t.down {
		return uuid.Nil, false, errors.New("down")
	}
	id, ok := t.host[host]
	return id, ok, nil
}

func (t *tenants) Cell(_ context.Context, id uuid.UUID) (string, error) {
	t.asked.Add(1)
	if t.down {
		return "", errors.New("down")
	}
	return t.cell[id], nil
}

// stand is a service of a cell that serves only some tenants.
func stand(t *testing.T, name string, serves *atomic.Pointer[uuid.UUID], means uuid.UUID) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ := io.ReadAll(r.Body)
		if here := serves.Load(); here == nil || *here != means {
			w.Header().Set(elsewhere, means.String())
			w.WriteHeader(http.StatusMisdirectedRequest)
			return
		}
		_, _ = fmt.Fprintf(w, "%s %s %s %q", name, r.Host, r.Header.Get("X-Forwarded-For"), got)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestARequestGoesToTheCellOfItsTenant(t *testing.T) {
	acme, other := uuid.New(), uuid.New()
	list := &tenants{
		host: map[string]uuid.UUID{"acme.example.com": acme},
		cell: map[uuid.UUID]string{
			acme:  "b",
			other: "default",
		},
	}
	var inDefault, inB atomic.Pointer[uuid.UUID]
	inB.Store(&acme)
	proxy, err := New(NewFinder(list, list), map[string]string{
		"default": stand(t, "default", &inDefault, acme),
		"b":       stand(t, "b", &inB, acme),
	}, "default")
	require.NoError(t, err)
	ask := func(host, body string, headers ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/x?y=1", strings.NewReader(body))
		r.Host, r.RemoteAddr = host, "10.0.0.1:99"
		r.Header.Set("X-Forwarded-For", "1.2.3.4")
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, r)
		return w
	}
	want := `b acme.example.com 1.2.3.4, 10.0.0.1 "hello"`
	assert.Equal(t, want, ask("acme.example.com", "hello").Body.String())
	before := list.asked.Load()
	assert.Equal(t, want, ask("acme.example.com", "hello").Body.String())
	assert.Equal(t, before, list.asked.Load(), "it is remembered")

	token := "Bearer x." + base64.RawURLEncoding.EncodeToString(
		[]byte(`{"tenantId":"`+acme.String()+`"}`),
	) + ".x"
	assert.Contains(
		t,
		ask("nobody.example.com", "", "Authorization", token).Body.String(),
		"b nobody",
	)
	assert.Contains(
		t,
		ask("nobody.example.com", "", "Cookie", "metap_session="+token[7:]).Body.String(),
		"b nobody",
	)
	assert.Contains(
		t,
		ask("nobody.example.com", "", "X-Tenant-ID", acme.String()).Body.String(),
		"b nobody",
	)

	// The cell knows better whose request it is, such as from the body of a sign-in.
	got := ask("nobody.example.com", "hello", "X-Tenant-ID", other.String())
	assert.Equal(t, `b nobody.example.com 1.2.3.4, 10.0.0.1 "hello"`, got.Body.String())

	// The list is away: what is known goes on.
	list.down = true
	assert.Equal(t, http.StatusOK, ask("acme.example.com", "").Code)
	assert.Equal(t, http.StatusServiceUnavailable, ask("new.example.com", "").Code)
	list.down = false

	// The tenant moves. Nobody serves it at first.
	inB.Store(nil)
	got = ask("acme.example.com", "hello")
	assert.Equal(t, http.StatusServiceUnavailable, got.Code)
	assert.Equal(t, "5", got.Header().Get("Retry-After"))
	assert.Empty(t, got.Header().Get(elsewhere))
	list.cell[acme] = "default"
	inDefault.Store(&acme)
	got = ask("acme.example.com", "hello")
	assert.Equal(
		t,
		`default acme.example.com 1.2.3.4, 10.0.0.1 "hello"`,
		got.Body.String(),
		"sent again with its body",
	)
}

func TestACellThatIsGoneStopsOnlyItsOwn(t *testing.T) {
	acme := uuid.New()
	list := &tenants{
		host: map[string]uuid.UUID{"acme.example.com": acme},
		cell: map[uuid.UUID]string{acme: "b"},
	}
	var here atomic.Pointer[uuid.UUID]
	here.Store(&acme)
	proxy, err := New(NewFinder(list, list), map[string]string{
		"default": stand(t, "default", &here, acme),
		"b":       "http://127.0.0.1:1",
	}, "default")
	require.NoError(t, err)
	for host, code := range map[string]int{"acme.example.com": 503, "else.example.com": 200} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = host
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, r)
		assert.Equal(t, code, w.Code, host)
	}
	_, err = New(NewFinder(list, list), map[string]string{"b": "http://b"}, "default")
	require.Error(t, err)
	_, err = New(NewFinder(list, list), map[string]string{"default": "podzone:4001"}, "default")
	require.Error(t, err)
}
