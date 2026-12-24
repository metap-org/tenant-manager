// Package dsn resolves a tenant's database connection string without storing one per tenant: the
// operator configures one template naming a {database} placeholder for each cell (a server), and a tenant's database name
// is derived from its id. Nothing a tenant, an admin of this service or a record can say changes
// which database a tenant gets: a stored cell only picks one of the servers the operator configured.
package dsn

import (
	"context"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/metap-org/metap/pkg/secrets"
)

const placeholder = "{database}"

var databaseName = regexp.MustCompile(`^tenant_[0-9a-f]{32}$`)

// ValidDatabaseName reports whether name is a database name this package will resolve.
func ValidDatabaseName(name string) bool { return databaseName.MatchString(name) }

// DefaultCell is the cell of a tenant that names none, and the only one of a deployment with one server.
const DefaultCell = "default"

var cellName = regexp.MustCompile(`^[a-z][a-z0-9]{0,19}$`)

// NewOneCellStore builds a Store for a process that serves one cell (registry.InCell). It knows no other server.
func NewOneCellStore(cell, template string, next secrets.Store) (*Store, error) {
	if !cellName.MatchString(cell) {
		return nil, fmt.Errorf("a cell is named with up to 20 characters a-z0-9, not %q", cell)
	}
	if strings.Count(template, placeholder) != 1 {
		return nil, fmt.Errorf("the DSN template must contain %s exactly once", placeholder)
	}
	return &Store{
		templates: map[string]string{cell: template},
		next:      next,
	}, nil
}

// Ref names a database in a cell, for DbCredentials.
func Ref(cell, database string) string {
	if cell == "" || cell == DefaultCell {
		return database
	}
	return cell + "/" + database
}

// Store is a secrets.Store whose DbCredentials answers from the template of a cell. Everything else is
// delegated to Next (nil refuses it).
type Store struct {
	templates map[string]string
	next      secrets.Store
}

var _ secrets.Store = (*Store)(nil)

// NewStore builds a Store. template holds {database} exactly once, e.g.
// "postgres://app:secret@db:5432/{database}?sslmode=require".
func NewStore(template string, next secrets.Store) (*Store, error) {
	return NewCellStore(map[string]string{DefaultCell: template}, next)
}

// NewCellStore builds a Store of several cells: the template of each by its name. One is DefaultCell.
func NewCellStore(templates map[string]string, next secrets.Store) (*Store, error) {
	if templates[DefaultCell] == "" {
		return nil, fmt.Errorf("the cell %s needs a DSN template", DefaultCell)
	}
	for name, template := range templates {
		if !cellName.MatchString(name) {
			return nil, fmt.Errorf("a cell is named with up to 20 characters a-z0-9, not %q", name)
		}
		if strings.Count(template, placeholder) != 1 {
			return nil, fmt.Errorf(
				"the DSN template of cell %s must contain %s exactly once", name, placeholder)
		}
	}
	return &Store{
		templates: maps.Clone(templates),
		next:      next,
	}, nil
}

// CellsFromEnv lists the cells in the order of TENANT_CELLS, such as "canary,b". Without DefaultCell in it,
// that one comes last.
func CellsFromEnv() []string {
	var names []string
	for name := range strings.SplitSeq(os.Getenv("TENANT_CELLS"), ",") {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if !slices.Contains(names, DefaultCell) {
		names = append(names, DefaultCell)
	}
	return names
}

// EnvOf reads a setting of a cell: key for DefaultCell, and key_NAME for the others, so
// TENANT_DSN_TEMPLATE and TENANT_DSN_TEMPLATE_B.
func EnvOf(key, cell string) (string, error) {
	if cell != DefaultCell {
		key += "_" + strings.ToUpper(cell)
	}
	value := os.Getenv(key)
	if value == "" {
		return "", fmt.Errorf("%s is required", key)
	}
	return value, nil
}

// FromEnv builds the Store of TENANT_CELLS and the TENANT_DSN_TEMPLATE of each. A product uses it with
// package registry.
func FromEnv(next secrets.Store) (*Store, error) {
	templates := map[string]string{}
	for _, cell := range CellsFromEnv() {
		template, err := EnvOf("TENANT_DSN_TEMPLATE", cell)
		if err != nil {
			return nil, err
		}
		templates[cell] = template
	}
	return NewCellStore(templates, next)
}

// For is the DSN of what Ref names: a tenant database in a known cell. Anything else is an error.
func (s *Store) For(ref string) (string, error) {
	cell, database, ok := strings.Cut(ref, "/")
	if !ok {
		cell, database = DefaultCell, ref
	}
	if !ValidDatabaseName(database) {
		return "", fmt.Errorf("%q is not a tenant database name", database)
	}
	template, ok := s.templates[cell]
	if !ok {
		return "", fmt.Errorf("there is no cell %q in TENANT_CELLS", cell)
	}
	return strings.Replace(template, placeholder, database, 1), nil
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
