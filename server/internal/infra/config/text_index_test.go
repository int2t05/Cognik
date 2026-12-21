package config

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClearEmbeddingModel(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.Mkdir("server", 0700))
	require.NoError(t, os.WriteFile(".env", []byte("COGNIK_EMBEDDING_MODEL=old-model\n"), 0600))
	t.Chdir("server")
	cfg := &AppConfig{}
	cfg.Embedding.Model = "old-model"
	next, persist, err := PrepareEnvChange(cfg, "COGNIK_EMBEDDING_MODEL", "")
	require.NoError(t, err)
	require.Empty(t, next.Embedding.Model)
	require.NoError(t, persist())
	loaded, err := ReadRuntimeEnv(cfg)
	require.NoError(t, err)
	require.Empty(t, loaded.Embedding.Model)
	require.Equal(t, "old-model", cfg.Embedding.Model)
	t.Setenv("COGNIK_EMBEDDING_MODEL", "")
	require.NoError(t, os.WriteFile("config.yaml", []byte("embedding:\n  model: stale-model\n"), 0600))
	boot, err := Load("config.yaml")
	require.NoError(t, err)
	require.Empty(t, boot.Embedding.Model)
}
