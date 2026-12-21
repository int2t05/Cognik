// Package identity 在 HTTP、Agent 与仓储之间传递服务端验证的账号。
package identity

import "context"

type accountKey struct{}

func WithUserID(ctx context.Context, id int64) context.Context {
	return context.WithValue(ctx, accountKey{}, id)
}

func UserID(ctx context.Context) int64 {
	id, _ := ctx.Value(accountKey{}).(int64)
	return id
}

type libraryKey struct{}

// WithLibrary 将会话绑定到单个库。0 表示只允许共享库，未绑定用于管理接口。
func WithLibrary(ctx context.Context, id int64) context.Context {
	return context.WithValue(ctx, libraryKey{}, id)
}
func Library(ctx context.Context) (int64, bool) {
	id, ok := ctx.Value(libraryKey{}).(int64)
	return id, ok
}
