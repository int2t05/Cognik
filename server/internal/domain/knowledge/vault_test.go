package knowledge

import (
	"cognik/internal/shared/pkg/identity"
	"github.com/stretchr/testify/require"
	"os"
	"testing"
)

func TestVaultConcurrentEditAndRecovery(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	name := "article.md"
	require.NoError(t, writeNote(root, name, "", "newer"))
	require.Error(t, writeNote(root, name, vaultHash("old"), "remote"))
	require.Error(t, writeNote(root, name, "", "remote"))
	require.NoError(t, root.Rename(name, pendingBackup(name)))
	require.NoError(t, recoverNote(root, name))
	got, err := readNote(root, name)
	require.NoError(t, err)
	require.Equal(t, "newer", got)
	require.NoError(t, root.Rename(name, pendingBackup(name)))
	require.NoError(t, writeNote(root, name, "", "editor"))
	require.NoError(t, recoverNote(root, name))
	got, err = readNote(root, name)
	require.NoError(t, err)
	require.Equal(t, "editor", got)
	require.NoError(t, root.WriteFile("AGENTS.md", []byte("prefer brevity"), 0600))
	cfg := VaultConfig{Root: dir, KBID: 10, UserID: 5, ReadAgents: true}
	ctx := identity.WithUserID(t.Context(), 5)
	require.Empty(t, cfg.Guidance(ctx))
	require.Empty(t, cfg.Guidance(identity.WithLibrary(ctx, 9)))
	require.Equal(t, "prefer brevity", cfg.Guidance(identity.WithLibrary(ctx, 10)))
}
