// Package auth 管理认证会话与登录限流。
package auth

import (
	"crypto/sha256"
	"fmt"

	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/errcode"

	"gorm.io/gorm"
)

const (
	loginFailureLimit  = 5
	loginWindowSeconds = 180
)

func loginKey(username string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(username)))
}

// admitLogin 在短事务内串行核对同一用户名，其他账号可并行认证。
func admitLogin(tx *gorm.DB, key string) error {
	var acquired bool
	if err := tx.Raw("SELECT pg_try_advisory_xact_lock(hashtextextended(?, 0))", "cognik:login:"+key).Scan(&acquired).Error; err != nil {
		return err
	}
	if !acquired {
		return AppError{Code: errcode.ErrParam, Message: "该账号正在登录，请稍后重试"}
	}
	var limited bool
	if err := tx.Raw(
		"SELECT EXISTS (SELECT 1 FROM auth_login_failures WHERE login_key = ? AND failures >= ? AND expires_at > clock_timestamp())",
		key, loginFailureLimit,
	).Scan(&limited).Error; err != nil {
		return err
	}
	if limited {
		return AppError{Code: errcode.ErrParam, Message: fmt.Sprintf("登录失败次数过多，请%d分钟后再试", loginWindowSeconds/60)}
	}
	return nil
}

// recordLoginFailure 从首个失败开始计时，后续失败沿用同一窗口。
func recordLoginFailure(tx *gorm.DB, key string) error {
	return tx.Exec(
		`INSERT INTO auth_login_failures (login_key, failures, expires_at)
		 VALUES (?, 1, statement_timestamp() + make_interval(secs => ?))
		 ON CONFLICT (login_key) DO UPDATE SET
		    failures = CASE WHEN auth_login_failures.expires_at <= statement_timestamp() THEN 1 ELSE auth_login_failures.failures + 1 END,
		    expires_at = CASE WHEN auth_login_failures.expires_at <= statement_timestamp() THEN EXCLUDED.expires_at ELSE auth_login_failures.expires_at END`,
		key, loginWindowSeconds,
	).Error
}

// clearLoginFailures 在会话提交的同一事务中清除该账号此前的失败次数。
func clearLoginFailures(tx *gorm.DB, key string) error {
	return tx.Where("login_key = ?", key).Delete(&model.AuthLoginFailure{}).Error
}
