package agent

import (
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/identity"
	"context"
	"errors"
	"testing"
)

func TestCatalogScopeAndRetry(t *testing.T) {
	calls := 0
	load := cachedCatalog(func(ctx context.Context) ([]model.KnowledgeBase, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("unavailable")
		}
		id, _ := identity.Library(ctx)
		return []model.KnowledgeBase{{ID: id}}, nil
	})
	for i, id := range []int64{0, 0, 0, 9, 9, 0} {
		rows, err := load(identity.WithLibrary(t.Context(), id))
		if i == 0 && err != nil {
			continue
		}
		if err != nil || len(rows) != 1 || rows[0].ID != id {
			t.Fatal(i, rows, err)
		}
	}
	if calls != 4 {
		t.Fatal(calls)
	}
}
