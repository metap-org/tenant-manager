// Package bootstrap declares what tenant-manager needs on a fresh deployment: the platform_admin role and
// what it may read. The first platform admin account is added through BOOTSTRAP_FILE (password from an
// environment variable), as for any metap service.
package bootstrap

import (
	"github.com/metap-org/metap/pkg/bootstrap"

	"github.com/metap-org/tenant-manager/entities"
)

func init() {
	bootstrap.Submit(func() bootstrap.Bootstrap {
		return bootstrap.Bootstrap{
			Roles: []string{entities.RolePlatformAdmin},
			Grants: []bootstrap.Grant{{
				Role: entities.RolePlatformAdmin, Entities: []string{"tm.*"},
				Actions: []string{"read", "create", "update", "delete", "transition"},
			}},
		}
	})
}
