package cellproxy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAListThatHangsStopsNobodyWhoWasHere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var m memory[string]
		value := "a"
		answers := func(context.Context) (string, error) { return value, nil }
		hangs := func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		}
		get := func(key string, ask func(context.Context) (string, error)) (string, time.Duration, error) {
			begin := time.Now()
			got, err := m.get(t.Context(), key, ask)
			return got, time.Since(begin), err
		}
		_, _, err := get("acme", answers)
		require.NoError(t, err)

		for range 20 {
			time.Sleep(remembered)
			got, took, err := get("acme", hangs)
			require.NoError(t, err)
			assert.Equal(t, "a", got)
			assert.Zero(t, took, "nobody waits")
		}
		_, took, err := get("new", hangs)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, limit, took)

		// A changed answer comes on the side, or at once when a cell said that the old one is wrong.
		time.Sleep(remembered)
		value = "b"
		got, _, _ := get("acme", answers)
		assert.Equal(t, "a", got)
		synctest.Wait()
		got, _, _ = get("acme", answers)
		assert.Equal(t, "b", got)
		value = "c"
		got, err = m.fresh(t.Context(), "acme", answers)
		require.NoError(t, err)
		assert.Equal(t, "c", got)

		time.Sleep(kept + time.Second)
		_, _, err = get(
			"acme",
			func(context.Context) (string, error) { return "", errors.New("away") },
		)
		require.Error(t, err, "too old")

		// Something that did not exist may exist now.
		value = ""
		_, _, _ = get("later", answers)
		value = "a"
		time.Sleep(remembered)
		got, _, _ = get("later", answers)
		assert.Equal(t, "a", got)
	})
}

func TestInventedAddressesDoNotEmptyTheMemory(t *testing.T) {
	var m memory[string]
	for i := range most + 1000 {
		m.write(strconv.Itoa(i), known[string]{})
	}
	assert.Len(t, m.known, most)
}

func TestACellThatHangsIsRefusedWhenItIsFull(t *testing.T) {
	slow, fast := uuid.New(), uuid.New()
	list := &tenants{cell: map[uuid.UUID]string{slow: "b", fast: "default"}}
	var arrived sync.WaitGroup
	arrived.Add(perCell)
	release := make(chan struct{})
	hangs := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		arrived.Done()
		<-release
	}))
	defer hangs.Close()
	works := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer works.Close()
	proxy, err := New(
		NewFinder(list, list),
		map[string]string{"default": works.URL, "b": hangs.URL},
		"default",
	)
	require.NoError(t, err)
	ask := func(tenant uuid.UUID) int {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("hello"))
		r.Header.Set("X-Tenant-ID", tenant.String())
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, r)
		return w.Code
	}
	var waiting sync.WaitGroup
	for range perCell {
		waiting.Go(func() { assert.Equal(t, http.StatusOK, ask(slow)) })
	}
	arrived.Wait()
	assert.Equal(t, http.StatusServiceUnavailable, ask(slow))
	assert.Equal(t, http.StatusOK, ask(fast))
	close(release)
	waiting.Wait()
	assert.Zero(t, proxy.kept.Load())
	arrived.Add(1)
	assert.Equal(t, http.StatusOK, ask(slow), "there is room again")
}
