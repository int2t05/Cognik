// Package account 用户账户业务逻辑（CRUD、冻结/恢复、管理员安全检查）。
package account

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"

	"cognik/internal/domain/system/audit"
	"cognik/internal/shared/dto/request"
	respDto "cognik/internal/shared/dto/response"
	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/errcode"
	"cognik/internal/shared/pkg/hash"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AppError 是 errcode.AppError 的类型别名。
type AppError = errcode.AppError

// UserService 用户管理服务。
type UserService struct {
	repo        *UserRepo
	auditWriter audit.AuditWriter
	db          *gorm.DB
}

// NewUserService 创建 UserService 实例。
func NewUserService(repo *UserRepo, auditWriter audit.AuditWriter, db *gorm.DB) *UserService {
	return &UserService{repo: repo, auditWriter: auditWriter, db: db}
}

// GetByID 根据 ID 获取用户详情（含角色列表）。
func (s *UserService) GetByID(ctx context.Context, id int64) (*respDto.UserDetailResponse, error) {
	user, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, AppError{Code: errcode.ErrNotFound, Message: "用户不存在"}
		}
		return nil, err
	}

	return s.toDetailResponse(ctx, user)
}

// List 查询用户列表（分页 + 关键词搜索）。
func (s *UserService) List(ctx context.Context, page, pageSize int, keyword string) (*respDto.UserListResponse, error) {
	users, total, err := s.repo.List(ctx, page, pageSize, keyword)
	if err != nil {
		return nil, err
	}

	userIDs := make([]int64, len(users))
	for i, u := range users {
		userIDs[i] = u.ID
	}
	roleNames, err := s.repo.BatchGetUserRoles(ctx, userIDs)
	if err != nil {
		return nil, err
	}

	details := make([]respDto.UserDetailResponse, 0, len(users))
	for _, user := range users {
		names := roleNames[user.ID]
		if names == nil {
			names = []string{}
		}
		details = append(details, respDto.UserDetailResponse{
			ID:         user.ID,
			Username:   user.Username,
			RealName:   user.RealName,
			Phone:      user.Phone,
			Email:      user.Email,
			Status:     user.Status,
			FirstLogin: user.FirstLogin,
			Roles:      names,
			CreatedAt:  user.CreatedAt.Format("2006-01-02 15:04:05"),
			UpdatedAt:  user.UpdatedAt.Format("2006-01-02 15:04:05"),
		})
	}

	return &respDto.UserListResponse{
		Users: details,
		Total: total,
	}, nil
}

// Create 创建用户。
func (s *UserService) Create(ctx context.Context, req request.CreateUserRequest) error {
	exists, err := s.repo.ExistsByUsername(ctx, req.Username)
	if err != nil {
		return err
	}
	if exists {
		return AppError{Code: errcode.ErrConflict, Message: "用户名已存在"}
	}

	if err := hash.ValidatePassword(req.Password); err != nil {
		return AppError{Code: errcode.ErrParam, Message: err.Error()}
	}

	passwordHash, err := hash.HashPassword(req.Password)
	if err != nil {
		return err
	}

	if err := validateUserInput(req.Username, req.RealName, req.Phone, req.Email); err != nil {
		return err
	}

	user := &model.User{
		Username:     strings.TrimSpace(req.Username),
		PasswordHash: passwordHash,
		RealName:     strings.TrimSpace(req.RealName),
		Phone:        strings.TrimSpace(req.Phone),
		Email:        strings.TrimSpace(req.Email),
		Status:       1,
		FirstLogin:   true,
	}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(user).Error; err != nil {
			return err
		}

		if len(req.RoleIDs) > 0 {
			txRepo := NewUserRepo(tx)
			if err := txRepo.AssignRoles(ctx, user.ID, req.RoleIDs); err != nil {
				return err
			}
		}

		if err := s.auditWriter.WriteWithTx(ctx, tx, 0, "user.create", "user", user.ID, ""); err != nil {
			return err
		}
		return nil
	})
}

// Update 更新用户基本信息。
func (s *UserService) Update(ctx context.Context, id, operatorID int64, req request.UpdateUserRequest) error {
	return s.withAdminProtection(ctx, func(tx *gorm.DB, txRepo *UserRepo) error {
		user, err := txRepo.GetByID(ctx, id)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return AppError{Code: errcode.ErrNotFound, Message: "用户不存在"}
		}
		if err != nil {
			return err
		}
		if err := tx.Model(user).UpdateColumns(map[string]interface{}{
			"real_name": strings.TrimSpace(req.RealName),
			"phone":     strings.TrimSpace(req.Phone),
			"email":     strings.TrimSpace(req.Email),
		}).Error; err != nil {
			return err
		}

		if err := txRepo.AssignRoles(ctx, id, req.RoleIDs); err != nil {
			return err
		}

		return s.auditWriter.WriteWithTx(ctx, tx, operatorID, "user.update", "user", id, "")
	})
}

// Freeze 冻结用户。
func (s *UserService) Freeze(ctx context.Context, id int64, operatorID int64) error {
	if id == operatorID {
		return AppError{Code: errcode.ErrParam, Message: "不能冻结自己的账号"}
	}

	return s.withAdminProtection(ctx, func(tx *gorm.DB, repo *UserRepo) error {
		target, err := repo.GetByID(ctx, id)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return AppError{Code: errcode.ErrNotFound, Message: "用户不存在"}
		}
		if err != nil {
			return err
		}
		if target.Status == model.StatusInactive {
			return AppError{Code: errcode.ErrAlreadyFrozen, Message: "用户已被冻结"}
		}
		if err := repo.UpdateStatus(ctx, id, int(model.StatusInactive)); err != nil {
			return err
		}
		return s.auditWriter.WriteWithTx(ctx, tx, operatorID, "user.freeze", "user", id, "")
	})
}

// Restore 恢复已冻结用户。
func (s *UserService) Restore(ctx context.Context, id, operatorID int64) error {
	user, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return AppError{Code: errcode.ErrNotFound, Message: "用户不存在"}
		}
		return err
	}

	if user.Status == model.StatusActive {
		return AppError{Code: errcode.ErrAlreadyActive, Message: "用户已处于正常状态"}
	}

	if err := s.repo.UpdateStatus(ctx, id, int(model.StatusActive)); err != nil {
		return err
	}
	s.auditWriter.Write(ctx, operatorID, "user.restore", "user", id, "")
	return nil
}

// withAdminProtection 串行化可能减少管理员数量的操作，状态、授权和审计一同提交或回滚。
func (s *UserService) withAdminProtection(ctx context.Context, change func(*gorm.DB, *UserRepo) error) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		repo := NewUserRepo(tx)
		var role model.Role
		lock := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("name = ?", model.RoleNameAdmin).Take(&role)
		if errors.Is(lock.Error, gorm.ErrRecordNotFound) {
			return change(tx, repo)
		}
		if lock.Error != nil {
			return lock.Error
		}
		before, err := repo.CountActiveAdmins(ctx)
		if err != nil {
			return err
		}
		if err := change(tx, repo); err != nil {
			return err
		}
		if before == 0 {
			return nil
		}
		remaining, err := repo.CountActiveAdmins(ctx)
		if err != nil {
			return err
		}
		if remaining == 0 {
			return AppError{Code: errcode.ErrParam, Message: "不能冻结或移除最后一个系统管理员"}
		}
		return nil
	})
}

// validateUserInput 校验用户输入字段格式。
func validateUserInput(username, realName, phone, email string) error {
	if strings.TrimSpace(username) == "" {
		return AppError{Code: errcode.ErrParam, Message: "用户名不能为空"}
	}
	if strings.TrimSpace(realName) == "" {
		return AppError{Code: errcode.ErrParam, Message: "姓名不能为空"}
	}
	if strings.TrimSpace(phone) == "" {
		return AppError{Code: errcode.ErrParam, Message: "手机号不能为空"}
	}
	phoneRe := regexp.MustCompile(`^1[3-9]\d{9}$`)
	if !phoneRe.MatchString(strings.TrimSpace(phone)) {
		return AppError{Code: errcode.ErrParam, Message: "手机号格式不正确"}
	}
	if email != "" {
		emailRe := regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)
		if !emailRe.MatchString(strings.TrimSpace(email)) {
			return AppError{Code: errcode.ErrParam, Message: "邮箱格式不正确"}
		}
	}
	return nil
}

// toDetailResponse 将 User 模型转为 UserDetailResponse。
func (s *UserService) toDetailResponse(ctx context.Context, user *model.User) (*respDto.UserDetailResponse, error) {
	roles, err := s.repo.GetUserRoles(ctx, user.ID)
	if err != nil {
		return nil, err
	}

	roleNames := make([]string, len(roles))
	roleIDs := make([]int64, len(roles))
	for i, role := range roles {
		roleNames[i] = role.Name
		roleIDs[i] = role.ID
	}

	return &respDto.UserDetailResponse{
		ID:         user.ID,
		Username:   user.Username,
		RealName:   user.RealName,
		Phone:      user.Phone,
		Email:      user.Email,
		Status:     user.Status,
		FirstLogin: user.FirstLogin,
		Roles:      roleNames,
		RoleIDs:    &roleIDs,
		CreatedAt:  user.CreatedAt.Format("2006-01-02 15:04:05"),
		UpdatedAt:  user.UpdatedAt.Format("2006-01-02 15:04:05"),
	}, nil
}

// BatchDelete 批量删除用户。
func (s *UserService) BatchDelete(ctx context.Context, operatorID int64, ids []int64) (int64, error) {
	if slices.Contains(ids, operatorID) {
		return 0, AppError{Code: errcode.ErrParam, Message: "不能删除自己的账号"}
	}
	var deleted int64
	err := s.withAdminProtection(ctx, func(tx *gorm.DB, repo *UserRepo) error {
		users, err := repo.BatchDelete(ctx, ids)
		if err != nil {
			return err
		}
		for _, user := range users {
			if err := s.auditWriter.WriteWithTx(ctx, tx, operatorID, "user.delete", "user", user.ID, ""); err != nil {
				return err
			}
		}
		deleted = int64(len(users))
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}
