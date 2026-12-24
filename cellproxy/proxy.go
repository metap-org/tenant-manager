package cellproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/metap-org/metap/pkg/kit/httpx"
	"github.com/metap-org/metap/pkg/kit/standard"
)

const (
	// elsewhere is the header with which a cell names the tenant that it does not serve.
	elsewhere = "X-Tenant-Elsewhere"
	// replayable is the largest body that is kept, to send it again to another cell.
	replayable = 1 << 20
	// perCell is the most connections to one service of one cell, so that one which hangs does not take all.
	perCell = 1000
)

var errMoving = errors.New("no cell serves this tenant right now")

// Proxy sends requests to one service, which every cell has.
type Proxy struct {
	finder *Finder
	cells  map[string]*url.URL
	home   string
	next   http.RoundTripper
	proxy  *httputil.ReverseProxy
}

var (
	_ http.Handler      = (*Proxy)(nil)
	_ http.RoundTripper = (*Proxy)(nil)
)

// New builds a Proxy. cells has the address of the service in each cell by its name, and home names the one that
// answers a request without a tenant.
func New(finder *Finder, cells map[string]string, home string) (*Proxy, error) {
	p := &Proxy{
		finder: finder,
		cells:  map[string]*url.URL{},
		home:   home,
	}
	for name, address := range cells {
		at, err := url.Parse(address)
		if err != nil || at.Host == "" || at.Scheme != "http" && at.Scheme != "https" {
			return nil, fmt.Errorf("the address of cell %s is no URL: %q", name, address)
		}
		p.cells[name] = at
	}
	if p.cells[home] == nil {
		return nil, fmt.Errorf("cell %s needs an address", home)
	}
	p.next = &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		MaxConnsPerHost:     perCell,
		MaxIdleConnsPerHost: 100,
		IdleConnTimeout:     time.Minute,
		// The answer goes on as it came.
		DisableCompression: true,
	}
	p.proxy = &httputil.ReverseProxy{
		Rewrite:      forward,
		Transport:    p,
		ErrorHandler: failed,
	}
	return p, nil
}

// forward keeps what the proxy in front said about the caller, and adds that proxy, as each one does.
func forward(r *httputil.ProxyRequest) {
	for _, name := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded"} {
		if said, ok := r.In.Header[name]; ok {
			r.Out.Header[name] = said
		}
	}
	if from, _, err := net.SplitHostPort(r.In.RemoteAddr); err == nil {
		r.Out.Header.Set("X-Forwarded-For",
			strings.Join(append(r.In.Header.Values("X-Forwarded-For"), from), ", "))
	}
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) { p.proxy.ServeHTTP(w, r) }

// RoundTrip sends the request to the cell of its tenant, and once more when that one says that the tenant is in
// another cell. It did nothing with the request then.
func (p *Proxy) RoundTrip(r *http.Request) (*http.Response, error) {
	tenant, cell, err := p.finder.Of(r)
	if err != nil {
		return nil, err
	}
	if p.cells[cell] == nil {
		if cell != "" {
			return nil, fmt.Errorf("cell %s has no address here", cell)
		}
		cell = p.home
	}
	again, err := body(r)
	if err != nil {
		return nil, err
	}
	response, err := p.send(r, cell)
	if err != nil || response.StatusCode != http.StatusMisdirectedRequest {
		return response, err
	}
	named, err := uuid.Parse(response.Header.Get(elsewhere))
	if err == nil {
		tenant = named
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	response.Body.Close() //nolint:errcheck
	if tenant == uuid.Nil || again == nil {
		return nil, errMoving
	}
	other, err := p.finder.again(r.Context(), tenant)
	if err != nil {
		return nil, err
	}
	// The same one: the tenant moved a moment ago, and that cell did not hear of it.
	if other == cell || p.cells[other] == nil {
		return nil, errMoving
	}
	r.Body = again()
	response, err = p.send(r, other)
	if err == nil && response.StatusCode == http.StatusMisdirectedRequest {
		response.Body.Close() //nolint:errcheck
		return nil, errMoving
	}
	return response, err
}

func (p *Proxy) send(r *http.Request, cell string) (*http.Response, error) {
	out := r.Clone(r.Context())
	at := p.cells[cell]
	out.URL.Scheme, out.URL.Host = at.Scheme, at.Host
	// The service finds the tenant by the address that the caller used.
	out.Host = r.Host
	response, err := p.next.RoundTrip(out)
	if err != nil {
		return nil, fmt.Errorf("cell %s: %w", cell, err)
	}
	return response, nil
}

// body reads a body that is small enough to be sent twice. The function is nil when it is not.
func body(r *http.Request) (func() io.ReadCloser, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return func() io.ReadCloser { return http.NoBody }, nil
	}
	if r.ContentLength < 0 || r.ContentLength > replayable {
		return nil, nil
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	open := func() io.ReadCloser { return io.NopCloser(bytes.NewReader(data)) }
	r.Body = open()
	return open, nil
}

func failed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		return // the caller left
	}
	message := "The service does not answer right now. Try again."
	if errors.Is(err, errMoving) {
		message = "This workspace moves right now. Try again."
	} else {
		slog.Error("a cell does not answer", "path", r.URL.Path, standard.LogError, err)
	}
	w.Header().Set("Retry-After", "5")
	httpx.ServiceErrorResponse(w, http.StatusServiceUnavailable, "tenant_unavailable", message, nil)
}
