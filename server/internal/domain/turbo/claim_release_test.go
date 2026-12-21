package turbo

import (
	"testing"

	systemconfig "cognik/internal/domain/system/config"
	"cognik/internal/shared/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestIndexedArticleChangedReleasesClaim(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, db.Exec("CREATE TABLE turbo_settings (id INTEGER,enabled BOOLEAN); INSERT INTO turbo_settings VALUES(1,true); CREATE TABLE tickets(id INTEGER,status INTEGER,related_article_id INTEGER,turbo_claim TEXT,turbo_ready_at DATETIME,updated_at DATETIME); CREATE TABLE knowledge_articles(id INTEGER,status INTEGER,process_status TEXT)").Error)
	require.NoError(t, db.Exec("INSERT INTO tickets VALUES(1,?,2,'lease',datetime('now','+1 minute'),NULL)", model.TicketStatusProcessing).Error)
	require.NoError(t, db.Exec("INSERT INTO knowledge_articles VALUES(2,?,'processing')", model.ArticleStatusPublished).Error)
	mode := systemconfig.NewTurboMode(db, nil)
	c := NewCurator(db, mode, nil, nil, nil)
	id := int64(2)
	item := model.Ticket{ID: 1, RelatedArticleID: &id, TurboClaim: "lease"}
	require.NoError(t, c.finish(t.Context(), item, reviewIndexed, ""))
	var count int64
	require.NoError(t, db.Table("tickets").Where("id=1 AND status=? AND turbo_claim='' AND turbo_ready_at IS NULL", model.TicketStatusProcessing).Count(&count).Error)
	require.Equal(t, int64(1), count)
}
