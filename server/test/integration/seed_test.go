//go:build integration

// Package integration_test 使用临时测试库核对部署种子数据。
package integration_test

import (
	"os"
	"path/filepath"
	"testing"

	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/hash"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestSeedData_Roles 验证预设角色数据。
func TestSeedData_Roles(t *testing.T) {
	db := setupSeedDB(t)

	var roles []model.Role
	require.NoError(t, db.Order("id ASC").Find(&roles).Error)

	require.GreaterOrEqual(t, len(roles), 4, "至少应有 4 个预设角色")

	roleNames := make(map[string]bool)
	for _, r := range roles {
		roleNames[r.Name] = true
	}
	assert.True(t, roleNames["系统管理员"], "应有系统管理员角色")
	assert.True(t, roleNames["团队成员"], "应有团队成员角色")
	assert.True(t, roleNames["知识库管理员"], "应有知识库管理员角色")
	assert.True(t, roleNames["普通成员"], "应有普通成员角色")
	t.Logf("✅ 角色数据: %d 个角色", len(roles))
}

// TestSeedData_Users 验证预设用户账号。
func TestSeedData_Users(t *testing.T) {
	db := setupSeedDB(t)

	var users []model.User
	require.NoError(t, db.Order("id ASC").Find(&users).Error)

	require.GreaterOrEqual(t, len(users), 6, "至少应有 6 个预设用户")

	// 验证 admin 账号
	var admin model.User
	err := db.Where("username = ?", "admin").First(&admin).Error
	require.NoError(t, err, "admin 账号应存在")
	assert.Equal(t, "系统管理员", admin.RealName)
	assert.Equal(t, int16(1), admin.Status, "admin 应为正常状态")
	// 验证密码哈希可校验
	assert.True(t, hash.CheckPassword(admin.PasswordHash, "Admin@123"),
		"admin 密码哈希应与 Admin@123 匹配")
	t.Logf("✅ admin 账号: username=%s, status=%d", admin.Username, admin.Status)

	// 验证报障人账号
	var reporter model.User
	err = db.Where("username = ?", "reporter1").First(&reporter).Error
	require.NoError(t, err, "reporter1 账号应存在")
	assert.True(t, reporter.FirstLogin, "reporter1 应为首次登录")
	t.Logf("✅ reporter1 账号: first_login=%v", reporter.FirstLogin)

	// 验证 reporter2 非首次登录
	var reporter2 model.User
	require.NoError(t, db.Where("username = ?", "reporter2").First(&reporter2).Error)
	assert.False(t, reporter2.FirstLogin, "reporter2 不应是首次登录")
	t.Logf("✅ reporter2 账号: first_login=false")
}

// TestSeedData_UserRoles 验证用户-角色关联。
func TestSeedData_UserRoles(t *testing.T) {
	db := setupSeedDB(t)

	var userRoles []model.UserRole
	require.NoError(t, db.Find(&userRoles).Error)

	assert.GreaterOrEqual(t, len(userRoles), 6, "至少应有 6 条用户-角色关联")
	t.Logf("✅ 用户-角色关联: %d 条", len(userRoles))

	// 验证 admin 有关联角色
	var admin model.User
	require.NoError(t, db.Where("username = ?", "admin").First(&admin).Error)
	var count int64
	require.NoError(t, db.Model(&model.UserRole{}).Where("user_id = ?", admin.ID).Count(&count).Error)
	assert.Greater(t, count, int64(0), "admin 应有关联角色")
	t.Logf("✅ admin 用户-角色关联: %d 条", count)
}

// TestSeedData_Menus 验证菜单数据。
func TestSeedData_Menus(t *testing.T) {
	db := setupSeedDB(t)

	var menus []model.Menu
	require.NoError(t, db.Order("id ASC").Find(&menus).Error)

	assert.GreaterOrEqual(t, len(menus), 7, "至少应有 7 个菜单")
	t.Logf("✅ 菜单数据: %d 个", len(menus))
}

// setupSeedDB 通过正式迁移建立测试表，再执行交付的种子 SQL。
func setupSeedDB(t *testing.T) *gorm.DB {
	t.Helper()
	ts := startAPITestServer(t)
	t.Cleanup(ts.close)
	cleanTables(t, ts.DB)
	seed, err := os.ReadFile(filepath.Join("..", "..", "migrations", "seed_essential.sql"))
	require.NoError(t, err)
	require.NoError(t, ts.DB.Exec(string(seed)).Error)
	return ts.DB
}
