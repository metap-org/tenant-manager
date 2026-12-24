// Package cellproxy sends each request to the cell of its tenant, when every cell has processes of its own
// (registry.InCell). It decides nothing about rights: a cell checks a request as if nobody stood in front.
package cellproxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"

	"github.com/metap-org/metap/pkg/kit/standard"
	"github.com/metap-org/metap/pkg/tenancy"
)

const (
	// remembered is how long an answer counts before somebody asks again.
	remembered = 30 * time.Second
	// kept is how long an older answer is still used, while a new one comes or the list of tenants is away. A cell
	// says when it is wrong.
	kept = time.Hour
	// pause is how long nobody asks again after a failure.
	pause = 5 * time.Second
	// limit bounds a question.
	limit = 3 * time.Second
	// most bounds the memory, as anybody can make up addresses.
	most = 200_000
)

// Directory knows in which cell a tenant is. registry.Registry is one.
type Directory interface {
	Cell(ctx context.Context, tenant uuid.UUID) (string, error)
}

// Hosts knows whose address a hostname is. lifecycle.Service is one.
type Hosts interface {
	TenantForHostname(ctx context.Context, host string) (uuid.UUID, bool, error)
}

// Finder finds the cell of a request and remembers it. All proxies of a process share one.
type Finder struct {
	directory Directory
	hosts     Hosts
	cells     memory[string]
	tenants   memory[uuid.UUID]
}

// NewFinder builds a Finder.
func NewFinder(directory Directory, hosts Hosts) *Finder {
	return &Finder{
		directory: directory,
		hosts:     hosts,
	}
}

// Of is the tenant and the cell of a request, both empty when it names no tenant. The tenant comes from the
// session, then from X-Tenant-ID, then from the address. A cell that thinks of another tenant says so.
func (f *Finder) Of(r *http.Request) (uuid.UUID, string, error) {
	tenant := claimed(r)
	if tenant == uuid.Nil {
		tenant, _ = uuid.Parse(r.Header.Get("X-Tenant-ID"))
	}
	if tenant == uuid.Nil {
		host, ok := tenancy.NormalizeHostname(r.Host)
		if !ok {
			return uuid.Nil, "", nil
		}
		var err error
		if tenant, err = f.tenants.get(
			r.Context(),
			host,
			func(ctx context.Context) (uuid.UUID, error) {
				id, _, err := f.hosts.TenantForHostname(ctx, host)
				return id, err
			},
		); err != nil ||
			tenant == uuid.Nil {
			return uuid.Nil, "", err
		}
	}
	cell, err := f.cell(r.Context(), tenant)
	return tenant, cell, err
}

func (f *Finder) cell(ctx context.Context, tenant uuid.UUID) (string, error) {
	return f.cells.get(ctx, tenant.String(), f.listed(tenant))
}

func (f *Finder) listed(tenant uuid.UUID) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) { return f.directory.Cell(ctx, tenant) }
}

// again asks although an answer is there, because a cell said that it is wrong.
func (f *Finder) again(ctx context.Context, tenant uuid.UUID) (string, error) {
	return f.cells.fresh(ctx, tenant.String(), f.listed(tenant))
}

// claimed is the tenant that the token of a request names. Nobody checked the token: whoever makes one up is sent
// to a cell that refuses it.
func claimed(r *http.Request) uuid.UUID {
	token, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !bearer {
		cookie, err := r.Cookie("metap_session")
		if err != nil {
			return uuid.Nil
		}
		token = cookie.Value
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return uuid.Nil
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return uuid.Nil
	}
	var claims struct {
		Tenant string `json:"tenantId"`
	}
	if json.Unmarshal(body, &claims) != nil {
		return uuid.Nil
	}
	tenant, _ := uuid.Parse(claims.Tenant)
	return tenant
}

// memory remembers answers. The zero value works.
type memory[V comparable] struct {
	mutex  sync.Mutex
	known  map[string]known[V]
	asking singleflight.Group
}

type known[V any] struct {
	value V
	// next is when to ask again, and end is until when the answer may be used.
	next, end time.Time
}

// get is the answer. Only the first question about a key waits: later there is an answer, and a new one comes on the
// side. So a list that hangs stops nobody who was here before. That something does not exist is worth a new question.
func (m *memory[V]) get(
	ctx context.Context,
	key string,
	ask func(context.Context) (V, error),
) (V, error) {
	var none V
	have, ok := m.read(key)
	now := time.Now()
	if ok && now.Before(have.next) {
		return have.value, nil
	}
	if ok && have.value != none && now.Before(have.end) {
		m.question(ctx, key, ask)
		return have.value, nil
	}
	return m.fresh(ctx, key, ask)
}

// fresh waits for a new answer. The one before stands in when there is none.
func (m *memory[V]) fresh(
	ctx context.Context,
	key string,
	ask func(context.Context) (V, error),
) (V, error) {
	var none V
	select {
	case <-ctx.Done():
		return none, ctx.Err()
	case result := <-m.question(ctx, key, ask):
		if result.Err != nil {
			return none, result.Err
		}
		return result.Val.(V), nil
	}
}

// question asks, once for all who want to know the same at a time.
func (m *memory[V]) question(
	ctx context.Context,
	key string,
	ask func(context.Context) (V, error),
) <-chan singleflight.Result {
	return m.asking.DoChan(key, func() (any, error) {
		// It is for all who wait, also when the first one leaves.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
		defer cancel()
		value, err := ask(ctx)
		now := time.Now()
		if err == nil {
			m.write(key, known[V]{value: value, next: now.Add(remembered), end: now.Add(kept)})
			return value, nil
		}
		have, ok := m.read(key)
		if !ok || !now.Before(have.end) {
			return value, err
		}
		slog.Warn("the list of tenants does not answer, going on with the last answer",
			standard.LogError, err)
		have.next = now.Add(pause)
		m.write(key, have)
		return have.value, nil
	})
}

func (m *memory[V]) read(key string) (known[V], bool) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	have, ok := m.known[key]
	return have, ok
}

func (m *memory[V]) write(key string, value known[V]) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if m.known == nil {
		m.known = map[string]known[V]{}
	}
	if _, ok := m.known[key]; !ok && len(m.known) >= most {
		// Any one goes. Whoever makes up addresses mostly pushes out the own ones.
		for old := range m.known {
			delete(m.known, old)
			break
		}
	}
	m.known[key] = value
}
