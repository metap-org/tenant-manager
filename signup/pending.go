package signup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/metap-org/metap/pkg/auth/identity"
)

// Signup tunables.
const (
	TTL            = 24 * time.Hour
	MaxPerEmailHr  = 3
	pendingTable   = `"tm"."tm_signups"`
	tokenByteCount = 32
)

// ErrLinkInvalid: unknown, expired or already used signup link.
var ErrLinkInvalid = errors.New("this signup link is invalid or has expired")

// Pending is a registration waiting for its emailed link to be confirmed.
type Pending struct {
	Email        string
	TenantName   string
	DisplayName  string
	PasswordHash string
	// Hostname is the host the workspace will answer on, "" when the deployment gives none.
	Hostname string

	// What restore needs to put the row back.
	tokenHash []byte
	expiresAt time.Time
	createdAt time.Time
}

func newToken() (string, []byte, error) {
	b := make([]byte, tokenByteCount)
	if _, err := rand.Read(b); err != nil {
		return "", nil, err
	}
	t := base64.RawURLEncoding.EncodeToString(b)
	return t, hashToken(t), nil
}

func hashToken(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// Registration is what a person asks for.
type Registration struct {
	Email       string
	Password    string
	TenantName  string
	DisplayName string
	// Address is the short name of the workspace, the first part of its hostname (Service.BaseDomain).
	Address string
}

// Create records a pending signup and returns the link token. token is "" (no error) when the address
// already asked MaxPerEmailHr times in the last hour: the caller says nothing either way. The password
// is hashed here and never stored in the clear. hostname is the workspace's, "" for none.
func Create(
	ctx context.Context,
	db identity.DBTX,
	reg Registration,
	hostname string,
	now time.Time,
) (string, error) {
	email, err := identity.NormalizeEmail(reg.Email)
	if err != nil {
		return "", err
	}
	hash, err := identity.HashPassword(reg.Password)
	if err != nil {
		return "", err
	}
	// The count and the insert are not locked together: a burst may squeeze one extra link through,
	// which only costs one more email to the address's owner.
	var n int
	if err := db.QueryRow(ctx, `SELECT count(*) FROM `+pendingTable+` WHERE lower(email) = lower($1) AND created_at > $2`,
		email, now.Add(-time.Hour)).
		Scan(&n); err != nil {
		return "", err
	}
	if n >= MaxPerEmailHr {
		return "", nil
	}
	token, tokenHash, err := newToken()
	if err != nil {
		return "", err
	}
	if _, err := db.Exec(
		ctx,
		`INSERT INTO `+pendingTable+` (token_hash, email, tenant_name, display_name, password_hash, expires_at, created_at, hostname)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		tokenHash,
		email,
		strings.TrimSpace(reg.TenantName),
		orNull(strings.TrimSpace(reg.DisplayName)),
		hash,
		now.Add(TTL),
		now,
		orNull(hostname),
	); err != nil {
		return "", err
	}
	return token, nil
}

// consume returns the pending signup behind token and removes it (single use), so of two requests with
// the same link only one gets it. It is its own statement: the caller holds no connection while it
// creates the tenant, and puts the row back with restore when that fails so the link stays usable.
func consume(ctx context.Context, db identity.DBTX, token string, now time.Time) (*Pending, error) {
	var p Pending
	var display, host *string
	p.tokenHash = hashToken(token)
	err := db.QueryRow(ctx, `DELETE FROM `+pendingTable+` WHERE token_hash = $1 AND expires_at > $2
		RETURNING email, tenant_name, display_name, password_hash, expires_at, created_at, hostname`, p.tokenHash, now).
		Scan(&p.Email, &p.TenantName, &display, &p.PasswordHash, &p.expiresAt, &p.createdAt, &host)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrLinkInvalid
	}
	if err != nil {
		return nil, err
	}
	if display != nil {
		p.DisplayName = *display
	}
	if host != nil {
		p.Hostname = *host
	}
	return &p, nil
}

// restore puts a consumed signup back after the registration it was consumed for failed. One that was
// already put back is left as it is.
func restore(ctx context.Context, db identity.DBTX, p *Pending) error {
	_, err := db.Exec(
		ctx,
		`INSERT INTO `+pendingTable+` (token_hash, email, tenant_name, display_name, password_hash, expires_at, created_at, hostname)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT (token_hash) DO NOTHING`,
		p.tokenHash,
		p.Email,
		p.TenantName,
		orNull(p.DisplayName),
		p.PasswordHash,
		p.expiresAt,
		p.createdAt,
		orNull(p.Hostname),
	)
	return err
}

func orNull(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Purge drops expired pending signups.
func Purge(ctx context.Context, db identity.DBTX, now time.Time) error {
	_, err := db.Exec(ctx, `DELETE FROM `+pendingTable+` WHERE expires_at < $1`, now)
	return err
}
