// Package auth 认证业务逻辑（登录、令牌刷新、密码修改、登出）。
package auth

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"time"

	"cognik/internal/domain/user/account"
	"cognik/internal/domain/user/role"
	"cognik/internal/infra/config"
	respDto "cognik/internal/shared/dto/response"
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/errcode"
	"cognik/internal/shared/pkg/hash"
	"cognik/internal/shared/pkg/jwt"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AppError 是 errcode.AppError 的类型别名。
type AppError = errcode.AppError

// AuthService 认证业务逻辑。
type AuthService struct {
	userRepo    *account.UserRepo
	menuRepo    *role.MenuRepo
	db          *gorm.DB
	jwtCfg      config.JWTConfig
	stopCleanup context.CancelFunc
	cleanupDone chan struct{}
}

// NewAuthService 创建 AuthService 实例。
func NewAuthService(userRepo *account.UserRepo, menuRepo *role.MenuRepo, db *gorm.DB, jwtCfg config.JWTConfig) *AuthService {
	cleanupCtx, stopCleanup := context.WithCancel(context.Background())
	s := &AuthService{
		userRepo:    userRepo,
		menuRepo:    menuRepo,
		db:          db,
		jwtCfg:      jwtCfg,
		stopCleanup: stopCleanup,
		cleanupDone: make(chan struct{}),
	}
	go s.cleanupExpiredAuthRecords(cleanupCtx)
	return s
}

// Shutdown 优雅关闭 AuthService。
func (s *AuthService) Shutdown() {
	s.stopCleanup()
	<-s.cleanupDone
}

// cleanupExpiredAuthRecords 定期回收会话和登录失败窗口。请求路径独立检查有效期。
func (s *AuthService) cleanupExpiredAuthRecords(ctx context.Context) {
	defer close(s.cleanupDone)
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cleanupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			for _, record := range []any{&model.AuthSession{}, &model.AuthLoginFailure{}} {
				if err := s.db.WithContext(cleanupCtx).Where("expires_at <= now()").Delete(record).Error; err != nil && ctx.Err() == nil {
					slog.Error("清理过期认证记录失败", "error", err)
				}
			}
			cancel()
		}
	}
}

// Login 用户登录。
func (s *AuthService) Login(ctx context.Context, username, password string) (*respDto.LoginResponse, error) {
	key := loginKey(username)
	var result *respDto.LoginResponse
	var credentialsRejected bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := admitLogin(tx, key); err != nil {
			return err
		}
		var err error
		result, err = s.loginAccount(ctx, tx, username, password)
		if errors.Is(err, errInvalidCredentials) {
			credentialsRejected = true
			return recordLoginFailure(tx, key)
		}
		if err != nil {
			return err
		}
		return clearLoginFailures(tx, key)
	})
	if err != nil {
		return nil, err
	}
	if credentialsRejected {
		return nil, AppError{Code: errcode.ErrParam, Message: errInvalidCredentials.Error()}
	}
	slog.Info("登录成功", "user_id", result.User.ID)
	return result, nil
}

var errInvalidCredentials = errors.New("用户名或密码错误")

// loginAccount 校验凭据并写入会话，事务由登录入口统一管理。
func (s *AuthService) loginAccount(ctx context.Context, tx *gorm.DB, username, password string) (*respDto.LoginResponse, error) {
	users := account.NewUserRepo(tx)
	user, err := users.GetByUsername(ctx, username)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			slog.Warn("登录失败：用户不存在", "username", username)
			return nil, errInvalidCredentials
		}
		return nil, AppError{Code: errcode.ErrUnknown, Message: "查询用户失败: " + err.Error()}
	}

	if !hash.CheckPassword(user.PasswordHash, password) {
		slog.Warn("登录失败：密码错误", "username", username)
		return nil, errInvalidCredentials
	}

	if user.Status != model.StatusActive {
		slog.Warn("登录被拒：账号已冻结", "username", username, "user_id", user.ID)
		return nil, AppError{Code: 10002, Message: "账号已被冻结"}
	}

	sessionID, err := uuid.NewRandom()
	if err != nil {
		return nil, err
	}
	session := model.AuthSession{
		ID: sessionID.String(), UserID: user.ID,
		ExpiresAt: time.Now().Add(s.jwtCfg.RefreshExpire).Truncate(time.Second),
	}
	refreshToken, err := jwt.GenerateRefreshToken(user.ID, session.ID, s.jwtCfg.Secret, session.ExpiresAt)
	if err != nil {
		return nil, err
	}
	user.FirstLogin = false
	result, err := s.buildLoginResponse(ctx, users, role.NewMenuRepo(tx), user, session.ID, refreshToken)
	if err != nil {
		return nil, err
	}
	// 锁定账号并重新校验密码，避免并发改密后用旧密码建立会话。
	var current model.User
	err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, user.ID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, AppError{Code: errcode.ErrParam, Message: errInvalidCredentials.Error()}
	}
	if err != nil {
		return nil, err
	}
	if current.Status != model.StatusActive {
		return nil, AppError{Code: errcode.ErrForbidden, Message: "账号不可用"}
	}
	if current.PasswordHash != user.PasswordHash {
		return nil, AppError{Code: errcode.ErrParam, Message: errInvalidCredentials.Error()}
	}
	if current.FirstLogin {
		if err := tx.Model(&current).Update("first_login", false).Error; err != nil {
			return nil, err
		}
	}
	if err := tx.Create(&session).Error; err != nil {
		return nil, err
	}
	return result, nil
}

// Logout 撤销刷新令牌所属的会话，重复调用仍成功。
func (s *AuthService) Logout(ctx context.Context, refreshToken string) error {
	claims, err := jwt.ParseToken(refreshToken, s.jwtCfg.Secret)
	if err != nil || claims.TokenType != "refresh" {
		return nil
	}
	if err := s.db.WithContext(ctx).Where("id = ? AND user_id = ?", claims.SessionID, claims.UserID).
		Delete(&model.AuthSession{}).Error; err != nil {
		return err
	}
	slog.Info("用户已退出登录", "user_id", claims.UserID)
	return nil
}

// RefreshToken 更新访问令牌，刷新令牌与会话共用固定有效期。
func (s *AuthService) RefreshToken(ctx context.Context, refreshToken string) (*respDto.LoginResponse, error) {
	claims, err := jwt.ParseToken(refreshToken, s.jwtCfg.Secret)
	if err != nil || claims.TokenType != "refresh" {
		return nil, AppError{Code: 10001, Message: "刷新令牌无效或已过期"}
	}

	var user model.User
	err = s.db.WithContext(ctx).
		Joins("JOIN auth_sessions ON auth_sessions.user_id = users.id AND auth_sessions.id = ? AND auth_sessions.expires_at > now()", claims.SessionID).
		First(&user, claims.UserID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, AppError{Code: 10001, Message: "登录会话已失效，请重新登录"}
	}
	if err != nil {
		return nil, err
	}
	if user.Status != model.StatusActive {
		return nil, AppError{Code: 10002, Message: "账号不可用"}
	}
	return s.buildLoginResponse(ctx, s.userRepo, s.menuRepo, &user, claims.SessionID, refreshToken)
}

// ChangePassword 修改密码。
func (s *AuthService) ChangePassword(ctx context.Context, userID int64, oldPwd, newPwd string) error {
	user, err := s.userRepo.GetByID(ctx, userID)
	if err != nil {
		return AppError{Code: errcode.ErrUnknown, Message: "查询用户失败: " + err.Error()}
	}

	if !hash.CheckPassword(user.PasswordHash, oldPwd) {
		slog.Warn("修改密码失败：旧密码错误", "user_id", userID)
		return AppError{Code: 10003, Message: "旧密码错误"}
	}

	if oldPwd == newPwd {
		return AppError{Code: errcode.ErrParam, Message: "新密码不能与旧密码相同"}
	}

	if err := hash.ValidatePassword(newPwd); err != nil {
		slog.Warn("修改密码失败：新密码不符合策略", "user_id", userID)
		return AppError{Code: 10003, Message: err.Error()}
	}

	newHash, err := hash.HashPassword(newPwd)
	if err != nil {
		return AppError{Code: errcode.ErrUnknown, Message: "密码哈希失败: " + err.Error()}
	}

	// 密码更新和全部会话撤销一起提交，并发改密时校验旧哈希。
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current model.User
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, userID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return AppError{Code: 10001, Message: "账号信息已变更，请重新登录"}
		}
		if err != nil {
			return err
		}
		if current.Status != model.StatusActive || current.PasswordHash != user.PasswordHash {
			return AppError{Code: 10001, Message: "账号信息已变更，请重新登录"}
		}
		if err := tx.Model(&current).Updates(map[string]any{"password_hash": newHash, "first_login": false}).Error; err != nil {
			return err
		}
		return tx.Where("user_id = ?", userID).Delete(&model.AuthSession{}).Error
	})
	if err != nil {
		return err
	}

	slog.Info("密码修改成功", "user_id", userID)
	return nil
}

// buildLoginResponse 组装登录响应（含角色、权限、菜单树、双令牌）。
func (s *AuthService) buildLoginResponse(ctx context.Context, users *account.UserRepo, menus *role.MenuRepo, user *model.User, sessionID, refreshToken string) (*respDto.LoginResponse, error) {
	roles, err := users.GetUserRoles(ctx, user.ID)
	if err != nil {
		return nil, AppError{Code: errcode.ErrUnknown, Message: "查询用户角色失败: " + err.Error()}
	}

	roleNames := make([]string, 0, len(roles))
	for _, role := range roles {
		roleNames = append(roleNames, role.Name)
	}

	permissions, err := users.GetUserPermissions(ctx, user.ID)
	if err != nil {
		return nil, AppError{Code: errcode.ErrUnknown, Message: "查询用户权限失败: " + err.Error()}
	}
	if permissions == nil {
		permissions = []string{}
	}

	menuTree, err := buildMenuTree(ctx, menus, roles)
	if err != nil {
		return nil, AppError{Code: errcode.ErrUnknown, Message: "查询用户菜单失败: " + err.Error()}
	}

	accessToken, err := jwt.GenerateAccessToken(
		user.ID, user.Username, roleNames, permissions,
		sessionID, s.jwtCfg.Secret, s.jwtCfg.AccessExpire,
	)
	if err != nil {
		return nil, AppError{Code: errcode.ErrUnknown, Message: "生成 access_token 失败: " + err.Error()}
	}

	return &respDto.LoginResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		User: respDto.UserInfo{
			ID:         user.ID,
			Username:   user.Username,
			RealName:   user.RealName,
			Phone:      user.Phone,
			Email:      user.Email,
			FirstLogin: user.FirstLogin,
		},
		Roles:       roleNames,
		Permissions: permissions,
		Menus:       menuTree,
	}, nil
}

// buildMenuTree 构建用户菜单树（admin 获取全部，非 admin 按角色聚合）。
func buildMenuTree(ctx context.Context, menuRepo *role.MenuRepo, roles []model.Role) ([]respDto.MenuItem, error) {
	isAdmin := false
	for _, role := range roles {
		if role.Name == model.RoleNameAdmin {
			isAdmin = true
			break
		}
	}

	var menus []model.Menu
	var err error

	if isAdmin {
		menus, err = menuRepo.ListMenus(ctx)
	} else {
		roleIDSlice := make([]int64, len(roles))
		for i, role := range roles {
			roleIDSlice[i] = role.ID
		}
		allMenus, menuErr := menuRepo.BatchGetRoleMenus(ctx, roleIDSlice)
		if menuErr != nil {
			return nil, menuErr
		}
		menuMap := make(map[int64]model.Menu)
		for _, m := range allMenus {
			menuMap[m.ID] = m
		}
		for _, m := range menuMap {
			menus = append(menus, m)
		}
	}

	if err != nil {
		return nil, err
	}

	return buildTree(menus, 0), nil
}

// buildTree 递归构建菜单树。
func buildTree(menus []model.Menu, parentID int64) []respDto.MenuItem {
	childrenMap := make(map[int64][]model.Menu)
	for _, m := range menus {
		childrenMap[m.ParentID] = append(childrenMap[m.ParentID], m)
	}

	return buildTreeWithMap(childrenMap, parentID)
}

// buildTreeWithMap 使用预构建 map 递归构建树。
func buildTreeWithMap(childrenMap map[int64][]model.Menu, parentID int64) []respDto.MenuItem {
	children := childrenMap[parentID]
	if len(children) == 0 {
		return []respDto.MenuItem{}
	}

	result := make([]respDto.MenuItem, 0, len(children))
	for _, m := range children {
		item := respDto.MenuItem{
			ID:        m.ID,
			Name:      m.Name,
			Path:      m.Path,
			Icon:      m.Icon,
			ParentID:  m.ParentID,
			SortOrder: m.SortOrder,
			Type:      m.Type,
			Children:  buildTreeWithMap(childrenMap, m.ID),
		}
		result = append(result, item)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].SortOrder < result[j].SortOrder
	})

	return result
}
