//go:build integration

// Package dbutil 为业务域测试提供统一的 PostgreSQL 连接和迁移。
package dbutil

import (
	"os"
	"strconv"
	"sync"
	"testing"

	"cognik/internal/infra/config"
	"cognik/internal/infra/database"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

var migrateOnce sync.Once
var migrateErr error

// Open 连接测试库，每个测试进程首次连接时迁移，测试结束关闭连接。
func Open(t testing.TB) *gorm.DB {
	t.Helper()
	port, err := strconv.Atoi(env("TEST_DB_PORT", "5432"))
	require.NoError(t, err)
	db, err := database.Init(config.DatabaseConfig{
		Host: env("TEST_DB_HOST", "127.0.0.1"), Port: port,
		User: env("TEST_DB_USER", "cognik"), Password: env("TEST_DB_PASSWORD", "cognik_dev"),
		DBName: env("TEST_DB_NAME", "cognik_test"), SSLMode: env("TEST_DB_SSLMODE", "disable"),
		MaxOpenConns: 4, MaxIdleConns: 2,
	})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	migrateOnce.Do(func() { migrateErr = database.AutoMigrate(db, 1536) })
	require.NoError(t, migrateErr)
	return db
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
