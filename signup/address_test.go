package signup

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAnAddressBecomesAHostname(t *testing.T) {
	for _, address := range []string{"acme", " Acme ", "a1b", "my-shop-2", strings.Repeat("a", 40)} {
		got, err := hostname(address, "app.example.com")
		require.NoError(t, err, address)
		assert.Equal(t, strings.ToLower(strings.TrimSpace(address))+".app.example.com", got)
	}
	for _, address := range []string{
		"", "ab", "1shop", "-acme", "acme-", "xn--80ak6aa92e", "a.b", "a_b", "cửa-hàng", "www", "Admin",
		strings.Repeat("a", 41),
	} {
		_, err := hostname(address, "app.example.com")
		require.ErrorIs(t, err, ErrInvalidAddress, address)
	}
}

func TestWithoutADomainThereAreNoAddresses(t *testing.T) {
	got, err := hostname("", "")
	require.NoError(t, err)
	assert.Empty(t, got)
	_, err = hostname("acme", "")
	require.ErrorIs(t, err, ErrNoAddresses)
}

func TestTheBaseDomainIsABareDomain(t *testing.T) {
	for _, ok := range []string{"", "localhost", "app.example.com"} {
		require.NoError(t, CheckBaseDomain(ok), ok)
	}
	for _, bad := range []string{"App.example.com", "https://example.com", "example.com:80", "example.com."} {
		require.Error(t, CheckBaseDomain(bad), bad)
	}
}
