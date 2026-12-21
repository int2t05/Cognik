//go:build integration

// Package integration_test 提供 API 集成测试的共享基础设施。
//
// 架构：httptest.NewServer 启动完整 Gin 路由 → net/http.Client 真实调用。
// 依赖链：DB → Repo → Service → Handler → Router（与 main.go 一致）。
// 每个测试独立调用 startAPITestServer，TRUNCATE 保证隔离。
//
// 三种预置用户类型覆盖全权限测试：
//   - Admin（系统管理员）：全部后台 + 门户权限
//   - Reporter（报障人）：仅门户端权限
//   - Operator（运维人员）：ticket:read/write + knowledge:read/write
//
// 运行：go test -tags=integration ./tests/integration/ -v -run "TestAPI"
package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"
	"cognik/internal/agent/store"
	agenttools "cognik/internal/agent/tools"
	"cognik/internal/domain/chat/session"
	"cognik/internal/domain/knowledge"
	"cognik/internal/domain/system/audit"
	systemconfig "cognik/internal/domain/system/config"
	"cognik/internal/domain/system/dashboard"
	"cognik/internal/domain/system/message"
	"cognik/internal/domain/ticket"
	"cognik/internal/domain/turbo"
	"cognik/internal/domain/user/account"
	"cognik/internal/domain/user/auth"
	"cognik/internal/domain/user/role"
	"cognik/internal/infra/adapter"
	"cognik/internal/infra/config"
	"cognik/internal/infra/database"
	"cognik/internal/infra/runtime"
	"cognik/internal/infra/storage"
	"cognik/internal/parser"
	"cognik/internal/rag"
	"cognik/internal/router"
	"cognik/internal/shared/pkg/hash"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// ── 测试服务器 ──────────────────────────────────────────

// apiTestServer 封装测试服务器及其依赖。
//
// 三种预置 token 覆盖全权限测试：
//   - AdminToken：系统管理员，拥有全部权限
//   - ReporterToken：报障人，仅门户端
//   - OperatorToken：运维人员，ticket + knowledge 读写
type apiTestServer struct {
	chatStore     store.ChatStore
	Server        *httptest.Server
	DB            *gorm.DB
	BaseURL       string
	AdminToken    string
	AdminID       int64
	ReporterToken string
	ReporterID    int64
	OperatorToken string
	OperatorID    int64
	authSvc       *auth.AuthService
	processor     *rag.Processor
	embedder      *rag.Embedder
	bm25          *rag.BM25Retriever
	knowledgeSvc  *knowledge.KnowledgeService
	docStorage    storage.StorageClient
	discovery     *turbo.Discovery
}

var apiSchema struct {
	sync.Once
	err error
}

// fixtureEmbedding 为每个文本生成 pgvector 测试列所需的确定性向量。
type fixtureEmbedding struct{ model string }

func (e fixtureEmbedding) DefaultModel() string {
	if e.model != "" {
		return e.model
	}
	return "bge-m3"
}

type fixtureSegmenter struct{}

func (fixtureSegmenter) Segment(content string) []string { return strings.Fields(content) }
func (fixtureSegmenter) Close()                          {}

// fixtureReranker 让接口验收分别覆盖真实分数语义和重排不可用时的降级。
type fixtureReranker struct{}

func (fixtureReranker) Rerank(_ context.Context, query string, candidates []adapter.RerankPassage) (*adapter.RerankResult, error) {
	if query != "检索验收" {
		return nil, fmt.Errorf("测试重排服务不可用")
	}
	result := &adapter.RerankResult{}
	for _, candidate := range candidates {
		result.Order = append(result.Order, candidate.ID)
		result.Scores = append(result.Scores, 0.85)
	}
	return result, nil
}

func (fixtureEmbedding) CreateEmbeddings(_ context.Context, req adapter.EmbeddingRequest) (*adapter.EmbeddingResponse, error) {
	vectors := make([][]float32, len(req.Input))
	for i := range vectors {
		vectors[i] = make([]float32, 1536)
		vectors[i][0] = 1
	}
	return &adapter.EmbeddingResponse{Embeddings: vectors, Dimension: 1536}, nil
}

// apiDatabaseConfig 获取集成测试共用的隔离数据库配置。
func apiDatabaseConfig() config.DatabaseConfig {
	dbCfg := config.DatabaseConfig{
		Host: "127.0.0.1", Port: 5432, User: "cognik",
		Password: "cognik_dev", DBName: "cognik_test", SSLMode: "disable",
		MaxOpenConns: 6, MaxIdleConns: 2,
	}
	if raw := os.Getenv("COGNIK_API_TEST_PORT"); raw != "" {
		port, err := strconv.Atoi(raw)
		if err != nil || port < 1 || port > 65535 {
			panic("COGNIK_API_TEST_PORT 必须为有效的 TCP 端口")
		}
		dbCfg.Port = port
	}
	if name := os.Getenv("COGNIK_API_TEST_DB"); name != "" {
		dbCfg.DBName = name
	}
	return dbCfg
}

func apiJWTConfig() config.JWTConfig {
	return config.JWTConfig{
		Secret: "test_secret_key_2024", AccessExpire: 2 * time.Hour, RefreshExpire: 168 * time.Hour,
	}
}

// startAPITestServer 迁移并清空测试数据库，启动完整的 API 测试服务器。
func startAPITestServer(t *testing.T) *apiTestServer {
	t.Helper()
	return startAPITestServerWithDiscovery(t, nil)
}

func startAPITestServerWithDiscovery(t *testing.T, discoveryModel func() *llm.ChatModel) *apiTestServer {
	t.Helper()
	return startAPITestServerWithModels(t, discoveryModel, nil)
}

func startAPITestServerWithModels(t *testing.T, discoveryModel func() *llm.ChatModel,
	streamFixture func(http.ResponseWriter, *http.Request, string, string) bool,
	configure ...func(*agent.ToolRegistry, string)) *apiTestServer {
	t.Helper()
	return startAPIWithAI(t, apiTestAI{embedding: fixtureEmbedding{}, segmenter: fixtureSegmenter{}, reranker: fixtureReranker{}, discovery: discoveryModel, stream: streamFixture, configure: configure})
}

// apiTestAI 限定模型依赖到单个测试服务，避免真实模型影响其他用例。
type apiTestAI struct {
	compressor   *agent.Compressor
	historyLimit int
	chat         *llm.ChatModel
	embedding    adapter.EmbeddingClient
	segmenter    rag.Segmenter
	reranker     adapter.Reranker
	discovery    func() *llm.ChatModel
	stream       func(http.ResponseWriter, *http.Request, string, string) bool
	configure    []func(*agent.ToolRegistry, string)
}

// openIntegrationDB 复用测试库迁移与清理，不启动模型服务。
func openIntegrationDB(t *testing.T, dbCfg config.DatabaseConfig) *gorm.DB {
	t.Helper()
	db, err := database.Init(dbCfg)
	require.NoError(t, err, "连接测试数据库失败")

	apiSchema.Do(func() { apiSchema.err = database.AutoMigrate(db, 1536) })
	require.NoError(t, apiSchema.err)
	cleanTables(t, db)

	return db
}

func startAPIWithAI(t *testing.T, ai apiTestAI) *apiTestServer {
	t.Helper()
	discoveryModel, streamFixture := ai.discovery, ai.stream
	gin.SetMode(gin.TestMode)

	dbCfg := apiDatabaseConfig()
	jwtCfg := apiJWTConfig()
	db := openIntegrationDB(t, dbCfg)

	// Repository 层
	userRepo, roleRepo, menuRepo := account.NewUserRepo(db), role.NewRoleRepo(db), role.NewMenuRepo(db)
	ticketRepo := ticket.NewTicketRepo(db)
	knowledgeRepo := knowledge.NewKnowledgeRepo(db)
	messageRepo := message.NewMessageRepo(db)
	auditRepo, dashboardRepo := audit.NewAuditRepo(db), dashboard.NewDashboardRepo(db)

	// Service 层
	authSvc := auth.NewAuthService(userRepo, menuRepo, db, jwtCfg)
	userSvc := account.NewUserService(userRepo, audit.NewAuditService(auditRepo), db)
	roleSvc := role.NewRoleService(roleRepo, menuRepo, audit.NewAuditService(auditRepo), db)
	messageSvc := message.NewMessageService(messageRepo)
	auditSvc := audit.NewAuditService(auditRepo)

	vectorStore, err := adapter.NewPgvectorStore(db)
	require.NoError(t, err)
	docStorage, err := storage.NewLocalStorageClient(t.TempDir(), "cognik-documents")
	require.NoError(t, err)
	docParser := parser.NewParser()
	chunker := rag.NewChunker(500, 100)
	embedder := rag.NewEmbedder(ai.embedding, 20)
	txManager := runtime.NewGormTxManager(db)
	processor := rag.NewProcessor(docParser, chunker, embedder, vectorStore, docStorage, 1)
	bm25 := rag.NewBM25Retriever(ai.segmenter, time.Hour).WithSource(knowledgeRepo)
	knowledgeSvc := knowledge.NewKnowledgeService(knowledgeRepo,
		knowledge.WithUserNames(userRepo), knowledge.WithAuditWriter(auditSvc), knowledge.WithMessageNotifier(messageSvc),
		knowledge.WithStorage(docStorage), knowledge.WithDocParser(docParser), knowledge.WithMaxUploadSize(1<<20),
		knowledge.WithChunker(chunker), knowledge.WithEmbedder(embedder), knowledge.WithVectorStore(vectorStore),
		knowledge.WithProcessor(processor),
		knowledge.WithEmbeddingDimension(1536), knowledge.WithDefaultEmbeddingModel(embedder.DefaultModel()))
	ticketSvc := ticket.NewTicketService(ticketRepo, auditSvc, txManager, messageSvc, knowledgeSvc, nil)
	chatStore, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "chat.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, chatStore.Close()) })
	dashboardSvc := dashboard.NewDashboardService(dashboardRepo.WithChatStore(chatStore))
	fixtureHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		var request struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err == nil && len(request.Messages) > 0 {
			last := request.Messages[len(request.Messages)-1]
			var toolDelta string
			content, ok := last.Content.(string)
			if ok && streamFixture != nil && streamFixture(w, r, last.Role, content) {
				return
			}
			if ok && last.Role == "user" {
				switch content {
				case "知识库目录验收":
					system, _ := request.Messages[0].Content.(string)
					catalog, _ := json.Marshal(system)
					fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\ndata: [DONE]\n\n", catalog)
					return
				case "对话检索验收":
					toolDelta = `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_kb","type":"function","function":{"name":"kb","arguments":"{\"action\":\"search\",\"kb_id\":1,\"query\":\"检索验收\"}"}}]}}]}`
				case "查东区归档指南", "查西区归档指南", "降级查询西区归档指南":
					query, region := "检索验收", "西区"
					switch content {
					case "查东区归档指南":
						region = "东区"
					case "降级查询西区归档指南":
						query = "检索降级验收"
					}
					args, _ := json.Marshal(map[string]any{
						"action": "search", "kb_id": 1, "query": query, "type": "guide", "tags": []string{region},
					})
					toolDelta = fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_kb","type":"function","function":{"name":"kb","arguments":%q}}]}}]}`, args)
				case turboPrivateQuestion, turboPersonalQuestion, turboEvidenceQuestion,
					"仅查知识库，如何核对归档？", "我们部门的归档流程是什么？", "我的报销单谁审批？", "需要哪些材料？":
					if content != turboPersonalQuestion && content != turboEvidenceQuestion {
						// 模拟改写丢失组织归属和范围限制。
						content = "办理事项核对"
					}
					args, _ := json.Marshal(map[string]any{"action": "search", "kb_id": 1, "query": content})
					toolDelta = fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_kb","type":"function","function":{"name":"kb","arguments":%q}}]}}]}`, args)
				case "对话检索降级验收":
					toolDelta = `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_kb_fallback","type":"function","function":{"name":"kb","arguments":"{\"action\":\"search\",\"kb_id\":1,\"query\":\"检索降级验收\"}"}}]}}]}`
				case "草稿防重验收":
					toolDelta = `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"draft_1","type":"function","function":{"name":"kb","arguments":"{\"action\":\"create\",\"kb_id\":1,\"title\":\"草稿防重\",\"content\":\"验收文本\",\"type\":\"note\"}"}},{"index":1,"id":"draft_2","type":"function","function":{"name":"kb","arguments":"{\"action\":\"create\",\"kb_id\":1,\"title\":\"草稿防重\",\"content\":\"验收文本\",\"type\":\"note\"}"}}]}}]}`
				case "工具脱敏验收":
					toolDelta = `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"model-owned-id-1","type":"function","function":{"name":"memory","arguments":"{\"action\":\"remember\",\"scope\":\"session\",\"key\":\"fixture-private-key\",\"text\":\"fixture-private-content\"}"}},{"index":1,"id":"model-owned-id-2","type":"function","function":{"name":"fixture-private-tool","arguments":"{}"}},{"index":2,"id":"model-owned-id-3","type":"function","function":{"name":"memory","arguments":"{\"action\":\"forget\",\"scope\":\"session\"}"}}]}}]}`
				}
			}
			if toolDelta != "" {
				fmt.Fprint(w, "data: "+toolDelta+"\n\n")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
				return
			}
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"本地测试回复\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		fmt.Fprint(w, `data: {"choices":[],"usage":{"prompt_tokens":28,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":16}}}`+"\n\ndata: [DONE]\n\n")
	})
	model := ai.chat
	maxSteps := 20
	var fixtureURL string
	if model == nil {
		modelServer := httptest.NewServer(fixtureHandler)
		t.Cleanup(modelServer.Close)
		fixtureURL = modelServer.URL + "/v1"
		modelTimeout := time.Second
		if streamFixture != nil {
			modelTimeout = 20 * time.Second
		}
		model = llm.NewChatModel(llm.ChatModelConfig{BaseURL: fixtureURL, Model: "fixture", Timeout: modelTimeout})
		maxSteps = 3
	}
	registry := agent.NewToolRegistry()
	registry.Register(agenttools.NewMemoryTool(agenttools.NewFileMemoryStore(t.TempDir(), 20)))
	registry.Register(agenttools.NewKBTool(agenttools.NewKBStoreImpl(
		rag.NewVectorRetriever(embedder, vectorStore), bm25, ai.reranker, knowledgeSvc, 5, rag.NewThresholdEvaluator(0.4, 0.7),
	)))
	for _, setup := range ai.configure {
		setup(registry, fixtureURL)
	}
	runner := agent.NewAgentRunner(agent.NewLoop(func() *llm.ChatModel { return model }, registry, agent.NewTaskRegistry(), maxSteps, 1, "",
		agent.WithKnowledgeCatalog(knowledgeRepo.ListKBNames), agent.WithCompressor(ai.compressor)))
	gateway := runtime.NewGateway[session.StreamEvent](func(evt session.StreamEvent, seq int) session.StreamEvent {
		evt.Seq = seq
		return evt
	})
	turboMode := systemconfig.NewTurboMode(db, auditSvc)
	if discoveryModel == nil {
		discoveryModel = func() *llm.ChatModel { return model }
	}
	discovery := turbo.NewDiscovery(db, turboMode, ticketSvc, discoveryModel)
	chat := session.NewChatHandler(session.NewChatService(chatStore, runner, gateway, session.WithHistoryLimit(ai.historyLimit), session.WithLibraryAccess(knowledgeSvc.CheckLibrary), session.WithKnowledgeGapRecorder(discovery.RecordGap)))

	// Handler → Router → HTTP Server
	handlers := &router.Handlers{
		Auth: auth.NewAuthHandler(authSvc), User: account.NewUserHandler(userSvc),
		Role: role.NewRoleHandler(roleSvc), Ticket: ticket.NewTicketHandler(ticketSvc),
		Knowledge: knowledge.NewKnowledgeHandler(knowledgeSvc),
		Message:   message.NewMessageHandler(messageSvc), Dashboard: dashboard.NewDashboardHandler(dashboardSvc),
		Audit: audit.NewAuditHandler(auditSvc), Chat: chat,
		Config: systemconfig.NewConfigHandler(&config.AppConfig{AppName: "Cognik"}, db, auditSvc, nil, turboMode),
	}

	r := router.Setup(&config.AppConfig{
		Server: config.ServerConfig{Mode: "debug", ReadTimeout: 15 * time.Second, WriteTimeout: 60 * time.Second},
		JWT:    jwtCfg, CORS: config.CORSConfig{AllowOrigins: "http://localhost:5173"},
		Database: dbCfg,
	}, userRepo, handlers, nil)

	srv := httptest.NewServer(r)
	ts := &apiTestServer{chatStore: chatStore, Server: srv, DB: db, BaseURL: srv.URL, authSvc: authSvc, processor: processor, embedder: embedder, bm25: bm25, knowledgeSvc: knowledgeSvc, discovery: discovery, docStorage: docStorage}

	// 预置三种用户（按角色权限从大到小创建，避免外键约束问题）
	ts.AdminID, ts.AdminToken = ts.seedAdmin(t)
	ts.OperatorID, ts.OperatorToken = ts.seedOperator(t)
	ts.ReporterID, ts.ReporterToken = ts.seedReporter(t)

	return ts
}

func (ts *apiTestServer) close() {
	ts.Server.Close()
	ts.authSvc.Shutdown()
	ts.processor.Stop()
	if sqlDB, err := ts.DB.DB(); err == nil {
		sqlDB.Close()
	}
}

// ── 种子用户 ────────────────────────────────────────────

// seedAdmin 创建系统管理员用户并返回 (userID, token)。
//
// 系统管理员拥有全部权限，是所有后台 API 测试的基础。
func (ts *apiTestServer) seedAdmin(t *testing.T) (int64, string) {
	t.Helper()
	db := ts.DB
	pwd := "Admin@123"
	hashed, err := hash.HashPassword(pwd)
	require.NoError(t, err)

	db.Exec(`INSERT INTO roles (name, description, permissions, created_at, updated_at)
		VALUES ('系统管理员', '系统全局管理',
		'["user:manage","ticket:read","ticket:write","ticket:manage","knowledge:read","knowledge:write","knowledge:create","knowledge:review","knowledge:manage","dashboard:read","audit:read","system:config"]',
		NOW(), NOW())`)
	var roleID int64
	db.Raw("SELECT id FROM roles WHERE name = '系统管理员'").Scan(&roleID)
	require.NotZero(t, roleID)

	db.Exec(`INSERT INTO users (username, password_hash, real_name, phone, status, first_login, created_at, updated_at)
		VALUES ('apitest_admin', $1, 'Admin', '13800009999', 1, false, NOW(), NOW())`, hashed)
	var userID int64
	db.Raw("SELECT id FROM users WHERE username = 'apitest_admin'").Scan(&userID)
	require.NotZero(t, userID)
	db.Exec(`INSERT INTO user_roles (user_id, role_id) VALUES ($1, $2)`, userID, roleID)

	resp := ts.do(t, http.MethodPost, "/api/v1/auth/login", map[string]string{"username": "apitest_admin", "password": pwd}, "")
	body := parseBody(t, resp)
	require.Equal(t, float64(0), body["code"], "管理员登录失败: %v", body["message"])
	data := body["data"].(map[string]interface{})
	return userID, data["access_token"].(string)
}

// seedReporter 创建报障人用户并返回 (userID, token)。
//
// 报障人仅拥有门户端权限，无任何后台管理权限。
func (ts *apiTestServer) seedReporter(t *testing.T) (int64, string) {
	t.Helper()
	db := ts.DB
	pwd := "Reporter@123"
	hashed, err := hash.HashPassword(pwd)
	require.NoError(t, err)

	db.Exec(`INSERT INTO roles (name, description, permissions, created_at, updated_at)
		VALUES ('报障人', '门户端用户', '[]', NOW(), NOW())`)
	var roleID int64
	db.Raw("SELECT id FROM roles WHERE name = '报障人'").Scan(&roleID)
	require.NotZero(t, roleID)

	db.Exec(`INSERT INTO users (username, password_hash, real_name, phone, status, first_login, created_at, updated_at)
		VALUES ('apitest_reporter', $1, 'Reporter', '13800008881', 1, false, NOW(), NOW())`, hashed)
	var userID int64
	db.Raw("SELECT id FROM users WHERE username = 'apitest_reporter'").Scan(&userID)
	require.NotZero(t, userID)
	db.Exec(`INSERT INTO user_roles (user_id, role_id) VALUES ($1, $2)`, userID, roleID)

	return userID, ts.loginAs(t, "apitest_reporter", pwd)
}

// seedOperator 创建运维人员用户并返回 (userID, token)。
//
// 运维人员拥有申告处理 (ticket:read/write) 和知识读写 (knowledge:read/write/create) 权限。
func (ts *apiTestServer) seedOperator(t *testing.T) (int64, string) {
	t.Helper()
	db := ts.DB
	pwd := "Operator@123"
	hashed, err := hash.HashPassword(pwd)
	require.NoError(t, err)

	db.Exec(`INSERT INTO roles (name, description, permissions, created_at, updated_at)
		VALUES ('运维人员', '处理申告和回访',
		'["ticket:read","ticket:write","ticket:manage","knowledge:read","knowledge:write","knowledge:create","knowledge:review"]',
		NOW(), NOW())`)
	var roleID int64
	db.Raw("SELECT id FROM roles WHERE name = '运维人员'").Scan(&roleID)
	require.NotZero(t, roleID)

	db.Exec(`INSERT INTO users (username, password_hash, real_name, phone, status, first_login, created_at, updated_at)
		VALUES ('apitest_operator', $1, 'Operator', '13800008882', 1, false, NOW(), NOW())`, hashed)
	var userID int64
	db.Raw("SELECT id FROM users WHERE username = 'apitest_operator'").Scan(&userID)
	require.NotZero(t, userID)
	db.Exec(`INSERT INTO user_roles (user_id, role_id) VALUES ($1, $2)`, userID, roleID)

	return userID, ts.loginAs(t, "apitest_operator", pwd)
}

// loginAs 登录指定用户并返回 access_token。
func (ts *apiTestServer) loginAs(t *testing.T, username, password string) string {
	t.Helper()
	resp := ts.do(t, http.MethodPost, "/api/v1/auth/login", map[string]string{
		"username": username, "password": password,
	}, "")
	body := parseBody(t, resp)
	if body["code"] != float64(0) {
		t.Fatalf("%s 登录失败: %v", username, body["message"])
	}
	return body["data"].(map[string]interface{})["access_token"].(string)
}

// ── 种子业务数据 ────────────────────────────────────────

// seedKB 创建知识库并返回 kbID。
func (ts *apiTestServer) seedKB(t *testing.T, name string) int64 {
	t.Helper()
	resp := ts.doAuth(t, http.MethodPost, "/api/v1/admin/knowledge-bases", map[string]interface{}{
		"name": name, "description": "test",
	})
	require.Equal(t, float64(0), parseBody(t, resp)["code"], "创建知识库失败")
	var id int64
	ts.DB.Raw("SELECT id FROM knowledge_bases WHERE name = $1", name).Scan(&id)
	return id
}

// seedArticle 在指定知识库中创建文章并返回 articleID。
func (ts *apiTestServer) seedArticle(t *testing.T, kbID int64, title, content string) int64 {
	t.Helper()
	resp := ts.doAuth(t, http.MethodPost, fmt.Sprintf("/api/v1/admin/knowledge-bases/%d/articles", kbID),
		map[string]interface{}{"title": title, "content": content})
	require.Equal(t, float64(0), parseBody(t, resp)["code"], "创建文章失败")
	var id int64
	ts.DB.Raw("SELECT id FROM knowledge_articles WHERE title = $1 ORDER BY id DESC LIMIT 1", title).Scan(&id)
	return id
}

// seedRole 创建角色并返回 roleID。
func (ts *apiTestServer) seedRole(t *testing.T, name string, perms []string) int64 {
	t.Helper()
	resp := ts.doAuth(t, http.MethodPost, "/api/v1/admin/roles", map[string]interface{}{
		"name": name, "description": "test", "permissions": perms,
	})
	require.Equal(t, float64(0), parseBody(t, resp)["code"], "创建角色失败")
	var id int64
	ts.DB.Raw("SELECT id FROM roles WHERE name = $1", name).Scan(&id)
	return id
}

// seedTicket 创建申告工单并返回 ticketID。
func (ts *apiTestServer) seedTicket(t *testing.T, title, desc, phone string) int64 {
	t.Helper()
	resp := ts.doReporter(t, http.MethodPost, "/api/v1/portal/tickets", map[string]interface{}{
		"title": title, "description": desc, "urgency": 1, "contact_phone": phone,
	})
	require.Equal(t, float64(0), parseBody(t, resp)["code"], "创建申告失败")
	var id int64
	ts.DB.Raw("SELECT id FROM tickets WHERE title = $1 ORDER BY id DESC LIMIT 1", title).Scan(&id)
	return id
}

// ── HTTP 请求 ───────────────────────────────────────────

// do 发送 HTTP 请求并返回响应。
func (ts *apiTestServer) do(t *testing.T, method, path string, body interface{}, token string) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, ts.BaseURL+path, r)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

// doAuth 使用管理员 token 发送请求。
func (ts *apiTestServer) doAuth(t *testing.T, method, path string, body interface{}) *http.Response {
	return ts.do(t, method, path, body, ts.AdminToken)
}

// doReporter 使用报障人 token 发送请求。
func (ts *apiTestServer) doReporter(t *testing.T, method, path string, body interface{}) *http.Response {
	return ts.do(t, method, path, body, ts.ReporterToken)
}

// doOperator 使用运维人员 token 发送请求。
func (ts *apiTestServer) doOperator(t *testing.T, method, path string, body interface{}) *http.Response {
	return ts.do(t, method, path, body, ts.OperatorToken)
}

// ── SSE ─────────────────────────────────────────────────

// doSSE 发送 SSE 流式请求并返回响应体和原始字节。
func (ts *apiTestServer) doSSE(t *testing.T, path string, body interface{}) (*http.Response, []byte) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, ts.BaseURL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+ts.AdminToken)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	respBody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	return resp, respBody
}

// ── 通用断言 ────────────────────────────────────────────

// parseBody 读取响应体并解析为 JSON map。
func parseBody(t *testing.T, resp *http.Response) map[string]interface{} {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]interface{}
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

// assertCode 断言响应的 code 等于期望值。
func assertCode(t *testing.T, resp *http.Response, code float64) {
	t.Helper()
	body := parseBody(t, resp)
	c, ok := body["code"].(float64)
	if !ok || c != code {
		t.Fatalf("code=%v (期望 %v), message=%v", body["code"], code, body["message"])
	}
}

// assertOK 断言响应成功 (code=0) 并返回 body。
func assertOK(t *testing.T, resp *http.Response) map[string]interface{} {
	t.Helper()
	body := parseBody(t, resp)
	c, ok := body["code"].(float64)
	if !ok || c != 0 {
		t.Fatalf("code=%v (期望 0), message=%v", body["code"], body["message"])
	}
	return body
}

// assertHTTPStatus 断言 HTTP 状态码。
func assertHTTPStatus(t *testing.T, resp *http.Response, status int) {
	t.Helper()
	if resp.StatusCode != status {
		t.Fatalf("HTTP status=%d (期望 %d)", resp.StatusCode, status)
	}
}

// assertUnauthorized 断言 code=10001（未认证）。
func assertUnauthorized(t *testing.T, resp *http.Response) {
	assertCode(t, resp, 10001)
}

// assertForbidden 断言 code=10002（无权限）。
func assertForbidden(t *testing.T, resp *http.Response) {
	assertCode(t, resp, 10002)
}

// assertNotFound 断言 code=10004（资源不存在）。
func assertNotFound(t *testing.T, resp *http.Response) {
	assertCode(t, resp, 10004)
}

// assertConflict 断言 code=10005（资源冲突）。
func assertConflict(t *testing.T, resp *http.Response) {
	assertCode(t, resp, 10005)
}

// assertBadRequest 断言 HTTP 400 和 code=10003。
func assertBadRequest(t *testing.T, resp *http.Response) {
	assertHTTPStatus(t, resp, http.StatusBadRequest)
	assertCode(t, resp, 10003)
}

// assertServerError 断言 code=99999（服务器内部错误）。
func assertServerError(t *testing.T, resp *http.Response) {
	assertCode(t, resp, 99999)
}

// ── 数据库清理 ──────────────────────────────────────────

// cleanTables 清空所有业务表，保证测试隔离。
func cleanTables(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Exec(`TRUNCATE TABLE
		knowledge_chunks, agent_draft_receipts, revision_file_cleanups, knowledge_articles, knowledge_bases, ticket_records, tickets, chat_messages, chat_sessions,
		messages, audit_logs, auth_login_failures, turbo_gaps, turbo_settings, user_roles, role_menus, users, roles, menus RESTART IDENTITY CASCADE`).Error)
}

// TestWorktreeDatabasePort 确保 API 测试不会在端口错误时回落到默认数据库。
func TestWorktreeDatabasePort(t *testing.T) {
	t.Setenv("COGNIK_API_TEST_DB", "cognik_scope_branch")
	t.Setenv("COGNIK_API_TEST_PORT", "15432")
	cfg := apiDatabaseConfig()
	require.Equal(t, 15432, cfg.Port)
	require.Equal(t, "cognik_scope_branch", cfg.DBName)
	for _, port := range []string{"invalid", "0", "65536"} {
		t.Setenv("COGNIK_API_TEST_PORT", port)
		require.Panics(t, func() { apiDatabaseConfig() })
	}
}
