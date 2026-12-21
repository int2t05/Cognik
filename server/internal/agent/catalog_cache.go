package agent

import (
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/identity"
	"context"
	"sync"
	"time"
)

type catalogLoader func(context.Context) ([]model.KnowledgeBase, error)

// 只缓存不可转为私库的共享目录。成员资格、正文和私库目录从不沿用旧结果。
func cachedCatalog(load catalogLoader) catalogLoader {
	var mu sync.Mutex
	var bases []model.KnowledgeBase
	var loaded time.Time
	var pending chan struct{}
	return func(ctx context.Context) ([]model.KnowledgeBase, error) {
		if id, bound := identity.Library(ctx); !bound || id != 0 {
			return load(ctx)
		}
		for {
			mu.Lock()
			if time.Since(loaded) < 5*time.Second {
				result := bases
				mu.Unlock()
				return result, nil
			}
			if wait := pending; wait != nil {
				mu.Unlock()
				select {
				case <-wait:
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			pending = make(chan struct{})
			mu.Unlock()
			result, err := load(ctx)
			mu.Lock()
			if err == nil {
				bases = result
				loaded = time.Now()
			}
			close(pending)
			pending = nil
			mu.Unlock()
			return result, err
		}
	}
}
