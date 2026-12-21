package knowledge

import (
	"cognik/internal/shared/model"
	"context"
	"github.com/stretchr/testify/require"
	"testing"
)

type interruptedIndexRepo struct{ knowledgeRepo }

func (interruptedIndexRepo) FindKBByID(context.Context, int64) (*model.KnowledgeBase, error) {
	panic("interrupted")
}
func TestRebuildKBIndexAfterPanic(t *testing.T) {
	dir := t.TempDir()
	for range 2 {
		require.PanicsWithValue(t, "interrupted", func() { RebuildKBIndex(interruptedIndexRepo{}, -1, dir) })
	}
}
