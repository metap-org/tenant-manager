// Package dsn resolves a tenant's database connection string without storing one per tenant: the
// operator configures one template naming a {database} placeholder, and a tenant's database name
// is derived from its id. Nothing a tenant, an admin of this service or a record can say changes
// which database a tenant gets.
package dsn

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/metap-org/metap/pkg/secrets"
)

const placeholder = "{database}"

var databaseName = regexp.MustCompile(`^tenant_[0-9a-f]{32}$`)

// ValidDatabaseName reports whether name is a database name this package will resolve.
func ValidDatabaseName(name string) bool { return databaseName.MatchString(name) }

// Store is a secrets.Store whose DbCredentials answers from the template. Everything else is
// delegated to Next (nil refuses it).
type Store struct {
	template string
	next     secrets.Store
}

var _ secrets.Store = (*Store)(nil)

// NewStore builds a Store. template holds {database} exactly once, e.g.
// "postgres://app:secret@db:5432/{database}?sslmode=require".
func NewStore(template string, next secrets.Store) (*Store, error) {
	if strings.Count(template, placeholder) != 1 {
		return nil, fmt.Errorf("the DSN template must contain %s exactly once", placeholder)
	}
	return &Store{
		template: template,
		next:     next,
	}, nil
}

// For is the DSN of a tenant database, or an error for a name that is not one.
func (s *Store) For(database string) (string, error) {
	if !ValidDatabaseName(database) {
		return "", fmt.Errorf("%q is not a tenant database name", database)
	}
	return strings.Replace(s.template, placeholder, database, 1), nil
}

func (s *Store) DbCredentials(_ context.Context, ref string) (*secrets.DbCreds, error) {
	dsn, err := s.For(ref)
	if err != nil {
		return nil, err
	}
	return &secrets.DbCreds{DSN: dsn}, nil
}

var errNoSecrets = fmt.Errorf("tenant-manager stores no general secrets")

func (s *Store) GetSecret(ctx context.Context, ref string) (string, error) {
	if s.next == nil {
		return "", errNoSecrets
	}
	return s.next.GetSecret(ctx, ref)
}

func (s *Store) PutSecret(ctx context.Context, ref, value string) error {
	if s.next == nil {
		return errNoSecrets
	}
	return s.next.PutSecret(ctx, ref, value)
}

func (s *Store) DeleteSecret(ctx context.Context, ref string) error {
	if s.next == nil {
		return errNoSecrets
	}
	return s.next.DeleteSecret(ctx, ref)
}
