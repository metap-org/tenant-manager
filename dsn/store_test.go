package dsn

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTheTemplateNeedsExactlyOnePlaceholder(t *testing.T) {
	_, err := NewStore("postgres://u:p@h/db", nil)
	require.Error(t, err)
	_, err = NewStore("postgres://u:p@h/{database}?x={database}", nil)
	require.Error(t, err)
	_, err = NewStore("postgres://u:p@h/{database}", nil)
	require.NoError(t, err)
}

func TestOnlyATenantDatabaseNameResolves(t *testing.T) {
	s, err := NewStore("postgres://u:p@h:5432/{database}?sslmode=disable", nil)
	require.NoError(t, err)
	name := "tenant_0123456789abcdef0123456789abcdef"

	creds, err := s.DbCredentials(context.Background(), name)
	require.NoError(t, err)
	assert.Equal(t, "postgres://u:p@h:5432/"+name+"?sslmode=disable", creds.DSN)

	for _, bad := range []string{"", "postgres", "tenant_x", "tenant_0123456789ABCDEF0123456789abcdef", name + "; DROP", "../" + name, "tenant_0123456789abcdef0123456789abcdef0"} {
		_, err := s.DbCredentials(context.Background(), bad)
		assert.Error(t, err, "%q", bad)
	}
}

func TestGeneralSecretsAreNotStoredHere(t *testing.T) {
	s, err := NewStore("postgres://u:p@h/{database}", nil)
	require.NoError(t, err)
	_, err = s.GetSecret(context.Background(), "x")
	assert.Error(t, err)
	assert.Error(t, s.PutSecret(context.Background(), "x", "v"))
	assert.Error(t, s.DeleteSecret(context.Background(), "x"))
}

func TestCells(t *testing.T) {
	const name = "tenant_00000000000000000000000000000001"
	t.Setenv("TENANT_CELLS", "canary, b,canary")
	t.Setenv("TENANT_DSN_TEMPLATE", "postgres://one/{database}")
	t.Setenv("TENANT_DSN_TEMPLATE_CANARY", "postgres://test/{database}")
	_, err := FromEnv(nil)
	require.ErrorContains(t, err, "TENANT_DSN_TEMPLATE_B")
	t.Setenv("TENANT_DSN_TEMPLATE_B", "postgres://two/{database}")
	require.Equal(t, []string{"canary", "b", "default"}, CellsFromEnv())
	s, err := FromEnv(nil)
	require.NoError(t, err)
	for ref, want := range map[string]string{
		Ref("", name):        "postgres://one/" + name,
		Ref("default", name): "postgres://one/" + name,
		Ref("b", name):       "postgres://two/" + name,
	} {
		got, err := s.For(ref)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	for _, bad := range []string{Ref("c", name), "b/postgres", "/" + name, "b/b/" + name} {
		_, err := s.For(bad)
		require.Error(t, err, bad)
	}
	_, err = NewCellStore(map[string]string{"b": "postgres://two/{database}"}, nil)
	require.Error(t, err)
}
