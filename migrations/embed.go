// Package migrations holds the SQL that creates and changes tenant-manager's own tables. The files
// are written by `tenant-manager migrate generate <name>`, reviewed and committed. They are
// embedded, so the binary applies exactly what it was built with.
package migrations

import "embed"

// FS is this directory.
//
//go:embed *
var FS embed.FS
