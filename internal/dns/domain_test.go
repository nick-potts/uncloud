package dns

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalChoice(t *testing.T) {
	dir := t.TempDir()
	require.Error(t, Set("", "apps.test"))
	require.Error(t, Set(dir, "test"))
	require.NoError(t, Set(dir, "Apps.Test."))
	got, err := Read(dir)
	require.NoError(t, err)
	require.Equal(t, Domain{Name: "apps.test"}, got)
	require.Error(t, Set(dir, "other.test"))
	_, err = Release(dir)
	require.Error(t, err)
	_, err = got.CreateRecords(t.Context(), nil)
	require.Error(t, err)
	require.NoError(t, Set(dir, ""))
	require.NoError(t, Set(dir, ""))
}

func TestReservationIsPrivateToThisOperator(t *testing.T) {
	ctx, dir := t.Context(), t.TempDir()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/domains" || r.Header.Get("Authorization") != "" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, `{"name":"apps.test","token":"test-only"}`)
	}))
	defer provider.Close()
	name, err := Reserve(ctx, dir, provider.URL)
	require.NoError(t, err)
	require.Equal(t, "apps.test", name)
	provider.Close()
	info, err := os.Stat(filepath.Join(dir, "domain.json"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	_, err = Reserve(ctx, dir, provider.URL)
	require.ErrorIs(t, err, configured)
	require.Error(t, Set(dir, ""))
	other, err := Read(t.TempDir())
	require.NoError(t, err)
	require.Empty(t, other)
	name, err = Release(dir)
	require.NoError(t, err)
	require.Equal(t, "apps.test", name)
	got, err := Read(dir)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestInvalidSettingsAreNeverOverwritten(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "domain.json")
	require.NoError(t, os.WriteFile(path, []byte("{"), 0o600))
	require.Error(t, Set(dir, "apps.test"))
	_, err := Release(dir)
	require.Error(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "{", string(data))
}
