package knowledge

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"strings"
	"time"

	"cognik/internal/shared/model"
	"cognik/internal/shared/pkg/identity"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type VaultConfig struct {
	Root              string
	KBID, UserID      int64
	Write, ReadAgents bool
}

func (s *KnowledgeService) VaultWorker(cfg VaultConfig) func(context.Context) {
	return func(ctx context.Context) {
		if cfg.Root == "" {
			return
		}
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		for {
			task, cancel := context.WithTimeout(ctx, 25*time.Second)
			err := s.SyncVault(task, cfg)
			cancel()
			if err != nil {
				slog.Warn("Vault 同步未完成", "kb", cfg.KBID, "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}
}

func vaultHash(body string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(body))) }

func readNote(root *os.Root, name string) (string, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return "", errors.New("文件类型或大小不受支持")
	}
	f, err := root.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return "", errors.New("读取笔记失败")
	}
	return string(data), nil
}

// 临时文件完整落盘后以硬链接占位，不覆盖编辑器新建的路径。旧版保留供恢复。
func writeNote(root *os.Root, name, base, body string) error {
	tmp := ".cognik-" + uuid.NewString()
	f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = io.WriteString(f, body)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if base == "" {
		return root.Link(tmp, name)
	}
	prior, err := readNote(root, name)
	if err != nil || vaultHash(prior) != base {
		return errors.New("本地版本已变化")
	}
	// 进程在腾出路径后退出时，下轮可根据稳定文件名恢复。
	backup := pendingBackup(name)
	if _, err := root.Lstat(backup); !errors.Is(err, fs.ErrNotExist) {
		return errors.New("已有待恢复的备份")
	}

	if err = root.Rename(name, backup); err != nil {
		return err
	}
	prior, err = readNote(root, backup)
	if err == nil && vaultHash(prior) == base {
		if err = root.Link(tmp, name); err == nil {
			return root.Rename(backup, tmp+".bak")
		}
	}
	if restore := root.Link(backup, name); restore != nil {
		return fmt.Errorf("并发编辑，请检查备份 %s", backup)
	}
	if err := root.Rename(backup, tmp+".bak"); err != nil {
		return err
	}
	return errors.New("写入竞争，已还原本地版本")
}

func pendingBackup(name string) string { return ".cognik-" + vaultHash(name) + ".pending" }

// 仅恢复遗留的写入中间态。用户新建的同名文件优先，旧内容另存备份。
func recoverNote(root *os.Root, name string) error {
	pending := pendingBackup(name)
	info, err := root.Lstat(pending)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("备份类型不受支持")
	}
	if err := root.Link(pending, name); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return root.Rename(pending, ".cognik-"+uuid.NewString()+".bak")
}

func (s *KnowledgeService) SyncVault(ctx context.Context, cfg VaultConfig) error {
	if cfg.UserID <= 0 || cfg.KBID <= 0 || cfg.Root == "" {
		return errors.New("Vault 未绑定")
	}
	ctx = identity.WithLibrary(identity.WithUserID(ctx, cfg.UserID), cfg.KBID)
	kb, err := s.repo.FindKBByID(ctx, cfg.KBID)
	if err != nil || kb.OwnerID == nil || *kb.OwnerID != cfg.UserID {
		return errors.New("Vault 仅允许绑定所有者个人库")
	}
	root, err := os.OpenRoot(cfg.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	var links []model.VaultLink
	var articles []struct{ ID, ProcessingVersion int64 }
	err = s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
		if err := tx.Where("kb_id=?", kb.ID).Find(&links).Error; err != nil {
			return err
		}
		return tx.Model(&model.KnowledgeArticle{}).Where("kb_id=? AND status=? AND process_status='completed'", kb.ID, model.ArticleStatusPublished).Select("id", "processing_version").Find(&articles).Error
	})
	if err != nil {
		return err
	}
	versions := make(map[int64]int64, len(articles))
	for _, a := range articles {
		versions[a.ID] = a.ProcessingVersion
	}
	mapped := map[int64]bool{}
	paths := map[string]model.VaultLink{}
	for _, l := range links {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !fs.ValidPath(l.Path) || strings.Contains(l.Path, "\\") {
			return errors.New("笔记路径无效")
		}
		if cfg.Write {
			if err := recoverNote(root, l.Path); err != nil {
				return err
			}
		}
		mapped[l.ArticleID] = true
		paths[l.Path] = l
	}
	failures := 0
	report := func(name string, err error) {
		if err != nil {
			failures++
			if failures <= 5 {
				slog.Warn("Vault 笔记未同步", "kb", kb.ID, "path_hash", vaultHash(name), "error", err)
			}
		}
	}
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, e error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e != nil {
			return e
		}
		if name == "." {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() || !strings.EqualFold(path.Ext(name), ".md") || strings.EqualFold(d.Name(), "AGENTS.md") {
			return nil
		}
		l := paths[name]
		delete(paths, name)
		body, e := readNote(root, name)
		if e == nil {
			version, exists := versions[l.ArticleID]
			// 逐篇比本地哈希，仅版本变化时回库读取正文。
			if exists && l.Version == version && l.Hash == vaultHash(body) {
				return nil
			}
			e = s.reconcileNote(ctx, kb, root, name, body, l, cfg.Write)
		}
		report(name, e)
		return nil
	})
	if err != nil {
		return err
	}
	// 首次导出先持久化空基线。写入中断后只补尚未生成的文件，不重建用户删除的笔记。
	for _, l := range paths {
		if l.Hash != "" || !cfg.Write {
			failures++
			continue
		}
		report(l.Path, s.exportNote(ctx, root, l))
	}
	if cfg.Write {
		for _, row := range articles {
			id := row.ID
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if mapped[id] {
				continue
			}
			name := fmt.Sprintf("Cognik-%d.md", id)
			if _, taken := paths[name]; taken {
				continue
			}
			if _, err := root.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
				report(name, errors.New("导出目标已占用"))
				continue
			}
			l := model.VaultLink{KBID: kb.ID, ArticleID: id, Path: name}
			e := s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error { return tx.Create(&l).Error })
			if e == nil {
				e = s.exportNote(ctx, root, l)
			}
			report(name, e)
		}
	}
	if failures != 0 {
		return fmt.Errorf("%d 篇笔记缺失、冲突或同步失败", failures)
	}
	return nil
}

func (s *KnowledgeService) exportNote(ctx context.Context, root *os.Root, l model.VaultLink) error {
	a, err := s.repo.FindArticleByID(ctx, l.ArticleID)
	if err != nil {
		return err
	}
	if a.KBID != l.KBID || a.Status != model.ArticleStatusPublished || a.ProcessStatus != "completed" || len(a.Content) > 1<<20 {
		return errors.New("文章无法导出")
	}
	if err := writeNote(root, l.Path, "", a.Content); err != nil {
		return err
	}
	return s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
		return tx.Model(&l).Where("hash=''").Updates(map[string]any{"hash": vaultHash(a.Content), "version": a.ProcessingVersion}).Error
	})
}

func (s *KnowledgeService) reconcileNote(ctx context.Context, kb *model.KnowledgeBase, root *os.Root, name, body string, l model.VaultLink, write bool) error {
	local := vaultHash(body)
	if l.ArticleID == 0 {
		title := strings.TrimSuffix(path.Base(name), path.Ext(name))
		_, err := s.saveNote(ctx, kb, nil, title, body, func(tx *gorm.DB, id int64) error {
			return tx.Create(&model.VaultLink{KBID: kb.ID, Path: name, ArticleID: id, Hash: local, Version: 1}).Error
		})
		return err
	}
	if !write && local == l.Hash {
		return nil
	}
	a, err := s.repo.FindArticleByID(ctx, l.ArticleID)
	if err != nil {
		return err
	}
	if a.KBID != kb.ID || a.Status != model.ArticleStatusPublished || a.ProcessStatus != "completed" || len(a.Content) > 1<<20 {
		return errors.New("关联文章不可同步")
	}
	remote := vaultHash(a.Content)
	if local == remote && remote == l.Hash && l.Version == a.ProcessingVersion {
		return nil
	}
	advance := func(tx *gorm.DB, hash string, version int64) error {
		res := tx.Model(&model.VaultLink{}).Where("kb_id=? AND path=? AND article_id=? AND hash=? AND version=?", kb.ID, name, a.ID, l.Hash, l.Version).Updates(map[string]any{"hash": hash, "version": version})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errors.New("基线已变化")
		}
		return nil
	}
	switch {
	case local == remote:
		return s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error { return advance(tx, local, a.ProcessingVersion) })
	case remote == l.Hash:
		_, err = s.saveNote(ctx, kb, a, a.Title, body, func(tx *gorm.DB, _ int64) error { return advance(tx, local, a.ProcessingVersion+1) })
		return err
	case local == l.Hash:
		if !write {
			return nil
		}
		return s.repo.RevisionTransaction(ctx, func(tx *gorm.DB) error {
			if err := advance(tx, remote, a.ProcessingVersion); err != nil {
				return err
			}
			return writeNote(root, name, local, a.Content)
		})
	default:
		return fmt.Errorf("双端冲突，保留两端，文章 %d", a.ID)
	}
}

// 仅在显式启用、匹配个人库和账号时读取偏好，管理员不继承这些偏好。
func (cfg VaultConfig) Guidance(ctx context.Context) string {
	id, ok := identity.Library(ctx)
	if !ok || id <= 0 || id != cfg.KBID || identity.UserID(ctx) != cfg.UserID || cfg.Root == "" || !cfg.ReadAgents || ctx.Err() != nil {
		return ""
	}
	root, err := os.OpenRoot(cfg.Root)
	if err != nil {
		return ""
	}
	defer root.Close()
	text, err := readNote(root, "AGENTS.md")
	if err != nil || len(text) > 8192 {
		return ""
	}
	return text
}
