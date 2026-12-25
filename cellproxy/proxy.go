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
	"sync"
	"sync/atomic"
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
	// replayableAll is how much of them all requests together keep. Beyond it a request is sent once only.
	replayableAll = 64 << 20
	// perCell is the most requests at a time to one service of one cell. More are refused and do not wait here, as a
	// cell that hangs would take the memory of all others.
	perCell = 1000
)

var (
	errMoving = errors.New("no cell serves this tenant right now")
	errFull   = errors.New("it has too many requests")
)

// Proxy sends requests to one service, which every cell has.
type Proxy struct {
	finder *Finder
	cells  map[string]*cell
	home   string
	kept   atomic.Int64
	next   http.RoundTripper
	proxy  *httputil.ReverseProxy
}

// cell is the service in one cell.
type cell struct {
	at *url.URL
	// places has an entry for each request that runs.
	places chan struct{}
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
		cells:  map[string]*cell{},
		home:   home,
	}
	for name, address := range cells {
		at, err := url.Parse(address)
		if err != nil || at.Host == "" || at.Scheme != "http" && at.Scheme != "https" {
			return nil, fmt.Errorf("the address of cell %s is no URL: %q", name, address)
		}
		p.cells[name] = &cell{at: at, places: make(chan struct{}, perCell)}
	}
	if p.cells[home] == nil {
		return nil, fmt.Errorf("cell %s needs an address", home)
	}
	p.next = &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		// With fewer, a cell with more requests than this gets a new connection for each one.
		MaxIdleConnsPerHost: perCell,
		IdleConnTimeout:     time.Minute,
		// The answer goes on as it came.
		DisableCompression: true,
	}
	p.proxy = &httputil.ReverseProxy{
		Rewrite:      forward,
		Transport:    p,
		ErrorHandler: failed,
		BufferPool:   &buffers{},
	}
	return p, nil
}

// buffers lends httputil the memory through which an answer goes.
type buffers struct{ pool sync.Pool }

func (b *buffers) Get() []byte {
	if buffer, ok := b.pool.Get().(*[]byte); ok {
		return *buffer
	}
	return make([]byte, 32<<10)
}

func (b *buffers) Put(buffer []byte) { b.pool.Put(&buffer) }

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
	tenant, name, err := p.finder.Of(r)
	if err != nil {
		return nil, err
	}
	if p.cells[name] == nil {
		if name != "" {
			return nil, fmt.Errorf("cell %s has no address here", name)
		}
		name = p.home
	}
	again, done, err := p.body(r)
	if err != nil {
		return nil, err
	}
	defer done()
	response, err := p.send(r, name)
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
	if other == name || p.cells[other] == nil {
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

func (p *Proxy) send(r *http.Request, name string) (*http.Response, error) {
	to := p.cells[name]
	select {
	case to.places <- struct{}{}:
	default:
		return nil, fmt.Errorf("cell %s: %w", name, errFull)
	}
	leave := sync.OnceFunc(func() { <-to.places })
	// The headers are httputil's copy already, and nobody changes them here.
	out, address := r.WithContext(r.Context()), *r.URL
	address.Scheme, address.Host = to.at.Scheme, to.at.Host
	out.URL = &address
	// The service finds the tenant by the address that the caller used.
	out.Host = r.Host
	response, err := p.next.RoundTrip(out)
	if err != nil {
		leave()
		return nil, fmt.Errorf("cell %s: %w", name, err)
	}
	// It has its place until the caller has the whole answer.
	if both, ok := response.Body.(io.ReadWriteCloser); ok {
		response.Body = &upgraded{
			ReadWriteCloser: both,
			leave:           leave,
		} // httputil writes to it, for a WebSocket
	} else {
		response.Body = &answer{ReadCloser: response.Body, leave: leave}
	}
	return response, nil
}

type answer struct {
	io.ReadCloser
	leave func()
}

func (a *answer) Close() error {
	defer a.leave()
	return a.ReadCloser.Close()
}

type upgraded struct {
	io.ReadWriteCloser
	leave func()
}

func (u *upgraded) Close() error {
	defer u.leave()
	return u.ReadWriteCloser.Close()
}

// body reads a body that is small enough to be sent twice. The first function opens it again, and is nil when it was not
// kept. The second one says that nobody needs it any more.
func (p *Proxy) body(r *http.Request) (open func() io.ReadCloser, done func(), err error) {
	done = func() {}
	if r.Body == nil || r.Body == http.NoBody {
		return func() io.ReadCloser { return http.NoBody }, done, nil
	}
	size := r.ContentLength
	if size < 0 || size > replayable {
		return nil, done, nil
	}
	if p.kept.Add(size) > replayableAll {
		p.kept.Add(-size)
		return nil, done, nil
	}
	done = func() { p.kept.Add(-size) }
	data, err := io.ReadAll(r.Body)
	if err != nil {
		done()
		return nil, nil, err
	}
	open = func() io.ReadCloser { return io.NopCloser(bytes.NewReader(data)) }
	r.Body = open()
	return open, done, nil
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
