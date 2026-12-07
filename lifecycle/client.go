package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/metap-org/metap/pkg/tenancy"
)

const maxResponseBytes = 1 << 20

// Client is the tenancy.WorkspaceLifecycle of a product service: it asks tenant-manager (Handler, mounted
// at /lifecycle) over HTTP. Plug it in with app.Options.Lifecycle.
type Client struct {
	// BaseURL is tenant-manager's origin, e.g. "http://tenant-manager:3000".
	BaseURL string
	// Secret is the shared lifecycle secret (tenant-manager's LIFECYCLE_SECRET).
	Secret string
	// HTTP is the client used; nil is a plain one with a 10 s timeout.
	HTTP *http.Client
}

var _ tenancy.WorkspaceLifecycle = (*Client)(nil)

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// do sends one request and returns the status and the (bounded) body.
func (c *Client) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(
		ctx,
		method,
		strings.TrimRight(c.BaseURL, "/")+"/lifecycle"+path,
		rd,
	)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Secret)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.client().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes))
	return res.StatusCode, b, err
}

func (c *Client) RequestDeletion(
	ctx context.Context,
	tenant uuid.UUID,
	_ time.Time,
	retention time.Duration,
) error {
	status, _, err := c.do(ctx, http.MethodPost, "/tenants/"+tenant.String()+"/deletion",
		map[string]int64{"retentionSeconds": int64(retention / time.Second)})
	return result(status, err)
}

func (c *Client) CancelDeletion(ctx context.Context, tenant uuid.UUID, _ time.Time) error {
	status, _, err := c.do(
		ctx,
		http.MethodPost,
		"/tenants/"+tenant.String()+"/deletion/cancel",
		nil,
	)
	return result(status, err)
}

func result(status int, err error) error {
	switch {
	case err != nil:
		return err
	case status == http.StatusNoContent || status == http.StatusOK:
		return nil
	case status == http.StatusConflict:
		return ErrState
	}
	return fmt.Errorf("tenant-manager answered %d", status)
}

func (c *Client) Name(ctx context.Context, tenant uuid.UUID) string {
	status, b, err := c.do(ctx, http.MethodGet, "/tenants/"+tenant.String(), nil)
	if err != nil || status != http.StatusOK {
		return ""
	}
	var out struct {
		Data struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if json.Unmarshal(b, &out) != nil {
		return ""
	}
	return out.Data.Name
}

func (c *Client) TenantForHostname(ctx context.Context, host string) (uuid.UUID, bool, error) {
	status, b, err := c.do(ctx, http.MethodGet, "/hostnames/"+url.PathEscape(host), nil)
	if err != nil {
		return uuid.Nil, false, err
	}
	if status == http.StatusNotFound {
		return uuid.Nil, false, nil
	}
	if status != http.StatusOK {
		return uuid.Nil, false, fmt.Errorf("tenant-manager answered %d", status)
	}
	var out struct {
		Data struct {
			TenantID uuid.UUID `json:"tenantId"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return uuid.Nil, false, err
	}
	return out.Data.TenantID, out.Data.TenantID != uuid.Nil, nil
}
