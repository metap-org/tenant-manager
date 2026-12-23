package signup

import (
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/metap-org/metap/pkg/tenancy"
)

// ErrInvalidAddress: the short name cannot be a workspace's address.
var ErrInvalidAddress = errors.New(
	"a workspace address is 3-40 lowercase letters, digits and single hyphens, " +
		"begins with a letter and is not a reserved word",
)

// ErrAddressTaken: another workspace answers on this address.
var ErrAddressTaken = errors.New("a workspace with this address already exists")

// ErrNoAddresses: an address was given, and this deployment has no domain to put it under.
var ErrNoAddresses = errors.New("this deployment does not give workspaces an address")

var addressPattern = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// reserved are names the platform uses itself or that would pass for it.
var reserved = []string{
	"account", "accounts", "admin", "api", "app", "assets", "auth", "autoconfig", "autodiscover",
	"billing", "blog", "cdn", "dashboard", "docs", "help", "login", "mail", "media", "platform",
	"root", "security", "signin", "signup", "smtp", "static", "status", "support", "system",
	"tenant", "tenants", "trial", "webmail", "www",
}

// CheckBaseDomain refuses a base domain no Host header could be under. Empty is fine: no addresses.
func CheckBaseDomain(domain string) error {
	if domain == "" {
		return nil
	}
	if got, ok := tenancy.NormalizeHostname(domain); !ok || got != domain {
		return errors.New("must be a bare lowercase domain, such as app.example.com")
	}
	return nil
}

// hostname is the host a workspace with this address answers on, "" when there are no addresses.
func hostname(address, baseDomain string) (string, error) {
	address = strings.ToLower(strings.TrimSpace(address))
	if baseDomain == "" {
		if address != "" {
			return "", ErrNoAddresses
		}
		return "", nil
	}
	if len(address) < 3 || len(address) > 40 || !addressPattern.MatchString(address) ||
		slices.Contains(reserved, address) {
		return "", ErrInvalidAddress
	}
	return address + "." + baseDomain, nil
}
