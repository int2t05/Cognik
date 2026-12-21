// Package main 是 Cognik 后端服务入口。
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	minio "github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"cognik/internal/agent"
	"cognik/internal/agent/llm"
	"cognik/internal/agent/store"
	agenttools "cognik/internal/agent/tools"
	"cognik/internal/domain/chat/session"
	"cognik/internal/domain/knowledge"
	"cognik/internal/domain/system/audit"
	sysconfig "cognik/internal/domain/system/config"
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
	opslog "cognik/internal/infra/log"
	"cognik/internal/infra/metrics"
	"cognik/internal/infra/runtime"
	"cognik/internal/infra/storage"
	"cognik/internal/parser"
	"cognik/internal/parser/mineru"
	"cognik/internal/rag"
	"cognik/internal/router"
	"cognik/internal/shared/model"
)

// app 持有所有已初始化的组件。
type app struct {
	logCleanup    func()
	reranker      adapter.Reranker
	vectorStore   adapter.VectorStore
	storageClient storage.StorageClient
	processor     *rag.Processor
	workers       []func(context.Context)
	authService   *auth.AuthService
	server        *http.Server
}

func main() {
	slog.Info("Cognik 服务启动中...")

	app, err := wireApp()
	if err != nil {
		slog.Error("装配应用失败", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err = app.run(ctx)
	stop()
	if err != nil {
		slog.Error("服务运行失败", "error", err)
		os.Exit(1)
	}
}

// wireApp 加载配置、初始化组件并注入依赖。
func wireApp() (_ *app, err error) {
	a := &app{}
	defer func() {
		if err != nil {
			a.closeComponents()
		}
	}()

	// 1. 加载配置
	cfg, err := config.Load("")
	if err != nil {
		return nil, fmt.Errorf("加载配置失败: %w", err)
	}

	// 初始化日志（路径由 data_root 派生）
	logDir := os.Getenv("COGNIK_LOG_DIR")
	if logDir == "" {
		logDir = filepath.Join(cfg.DataRoot, "logs")
	}
	if cleanup, err := opslog.Init(logDir); err != nil {
		slog.Warn("日志文件输出不可用，仅输出到控制台", "dir", logDir, "error", err)
	} else {
		a.logCleanup = cleanup
	}

	// 生产模式 JWT 密钥非空校验
	if cfg.JWT.Secret == "" {
		if cfg.Server.Mode == "release" {
			return nil, fmt.Errorf("JWT 密钥为空，生产模式不允许启动，请设置 COGNIK_JWT_SECRET")
		}
		slog.Warn("JWT 密钥为空，JWT 认证功能不可用（仅调试模式允许）")
	}

	// 2. 数据库
	db, err := database.Init(cfg.Database)
	if err != nil {
		return nil, fmt.Errorf("数据库连接失败: %w", err)
	}
	slog.Info("数据库连接成功")

	// AutoMigrate（开发环境自动迁移，生产环境通过 COGNIK_DB_SKIP_MIGRATE 跳过）
	if os.Getenv("COGNIK_DB_SKIP_MIGRATE") == "true" {
		slog.Info("已跳过数据库自动迁移（COGNIK_DB_SKIP_MIGRATE=true）")
	} else {
		if err := database.AutoMigrate(db, cfg.Embedding.Dimension); err != nil {
			return nil, fmt.Errorf("数据库迁移失败: %w", err)
		}
		slog.Info("数据库迁移完成", "embedding_dim", cfg.Embedding.Dimension)

		// AutoSeed：首次启动加载种子数据（之后跳过）
		if err := database.AutoSeed(db); err != nil {
			return nil, fmt.Errorf("种子数据加载失败: %w", err)
		}
	}

	// 3. Adapter 层
	// LLM 调用走 ChatModel（agent 域），此处仅保留 Embedding/Rerank/VectorStore。
	embedBaseURL := cfg.EmbeddingEndpoint()
	embedAPIKey := cfg.Embedding.APIKey
	if embedAPIKey == "" {
		embedAPIKey = cfg.LLM.APIKey
	}
	embedTimeout := cfg.Embedding.Timeout
	if embedTimeout <= 0 {
		embedTimeout = 30 * time.Second
	}
	embeddingClient := adapter.NewOpenAIEmbeddingClient(embedBaseURL, embedAPIKey, cfg.Embedding.Model, cfg.Embedding.Dimension, embedTimeout)
	slog.Info("LLM/Embedding 客户端已初始化",
		"llm_base_url", cfg.LLM.BaseURL,
		"embedding_base_url", embedBaseURL,
		"llm_model", cfg.LLM.Model,
		"embedding_model", cfg.Embedding.Model,
		"embed_key_len", len(embedAPIKey),
		"embed_key_prefix", maskKey(embedAPIKey))

	// Cross-encoder 重排序
	if cfg.Rerank.Enabled && cfg.Rerank.PythonPath != "" && cfg.Rerank.ScriptPath != "" {
		if reranker := adapter.NewSubprocessReranker(cfg.Rerank.PythonPath, cfg.Rerank.ScriptPath); reranker != nil {
			a.reranker = reranker
		}
		slog.Info("Cross-encoder 重排序已启用", "python", cfg.Rerank.PythonPath, "script", cfg.Rerank.ScriptPath)
	} else {
		slog.Info("Cross-encoder 重排序已禁用，将降级跳过")
	}

	// pgvector 向量存储
	vectorStore, err := adapter.NewPgvectorStore(db)
	if err != nil {
		slog.Warn("pgvector 初始化失败，向量检索/知识发布功能将不可用", "error", err)
		// 不阻塞启动，降级到纯 BM25
	} else {
		a.vectorStore = vectorStore
		// HNSW 查询时 ef_search（必须 ≥ topK，越大召回越高、延迟越大；默认 100 达 95%+ recall）。
		efSearch := envInt("COGNIK_AI_EF_SEARCH", 100)
		vectorStore.SetEfSearch(efSearch)
		slog.Info("pgvector VectorStore 已连接", "ef_search", efSearch)
	}

	// 文件存储（按 driver 选择 LocalStorageClient 或 MinIOClient；单桶，状态由目录区分）
	bucket := cfg.Storage.Buckets.Documents
	switch cfg.Storage.Driver {
	case "minio":
		minioEndpoint := cfg.Storage.MinIO.Endpoint
		minioClient, err := minio.New(minioEndpoint, &minio.Options{
			Creds:  credentials.NewStaticV4(cfg.Storage.MinIO.AccessKey, cfg.Storage.MinIO.SecretKey, ""),
			Secure: cfg.Storage.MinIO.UseSSL,
		})
		if err != nil {
			slog.Error("MinIO 客户端创建失败，文档上传将降级", "error", err)
		} else if mc, err := storage.NewMinIOClient(minioClient, bucket); err != nil {
			slog.Error("MinIO bucket 初始化失败，文档上传将降级", "error", err)
		} else {
			a.storageClient = mc
			slog.Info("MinIO 对象存储已连接", "endpoint", minioEndpoint)
		}
	default:
		lsc, err := storage.NewLocalStorageClient(cfg.Storage.Local.BaseDir, bucket)
		if err != nil {
			slog.Error("本地存储初始化失败，文档上传将降级", "error", err)
		} else {
			a.storageClient = lsc
			slog.Info("本地文件存储已就绪", "base_dir", cfg.Storage.Local.BaseDir)
		}
	}

	// 4. Repository 层
	userRepo := account.NewUserRepo(db)
	roleRepo := role.NewRoleRepo(db)
	ticketRepo := ticket.NewTicketRepo(db)
	knowledgeRepo := knowledge.NewKnowledgeRepo(db)
	messageRepo := message.NewMessageRepo(db)
	auditRepo := audit.NewAuditRepo(db)
	auditService := audit.NewAuditService(auditRepo)

	// 5. Service 层
	txManager := runtime.NewGormTxManager(db)
	menuRepo := role.NewMenuRepo(db)

	// 用户状态缓存（减少每个 API 请求的 DB 查询）
	slog.Info("用户状态缓存已创建", "ttl", "30s")

	a.authService = auth.NewAuthService(userRepo, menuRepo, db, cfg.JWT)
	userService := account.NewUserService(userRepo, auditService, db)
	roleService := role.NewRoleService(roleRepo, menuRepo, auditService, db)
	messageService := message.NewMessageService(messageRepo)

	// RAG 引擎组件
	// batchSize 仅影响索引侧吞吐（单 query 文本与 batch 无关）；查询侧走单文本缓存路径。
	embedder := rag.NewEmbedder(embeddingClient, envInt("COGNIK_AI_EMBED_BATCH", 20))
	// 查询侧 embedding 缓存（LRU + TTL）；仅单文本命中，索引批旁路。
	embedder.SetQueryCache(
		envDuration("COGNIK_AI_QUERY_EMBED_CACHE_TTL", 10*time.Minute),
		envInt("COGNIK_AI_QUERY_EMBED_CACHE_MAX", 1000),
	)

	// 文档解析器：MinerU 云端高精度优先，本地纯 Go 库兜底
	var mineruEngine *mineru.Engine
	if cfg.Parser.Engine == "mineru" {
		mineruEngine = mineru.NewEngine(cfg.Parser.MinerU)
		if mineruEngine != nil {
			slog.Info("MinerU 云端解析引擎已启用", "endpoint", cfg.Parser.MinerU.Endpoint)
		} else {
			slog.Warn("MinerU API Key 为空，降级到本地解析", "engine", cfg.Parser.Engine)
		}
	}
	docParser := parser.NewParser(parser.WithMinerU(mineruEngine))
	chunker := rag.NewChunker(cfg.AI.ChunkSize, cfg.AI.ChunkOverlap)

	// 向量检索器：kb(action=search) 通过 KBStore 封装纯检索原语（BM25+pgvector→RRF→rerank）。
	// 关键词索引在冷启动、失效或过期时从持久化分块加载。
	vectorRetriever := rag.NewVectorRetriever(embedder, a.vectorStore)

	bm25TTL := 30 * time.Minute
	if s := os.Getenv("COGNIK_AI_BM25_REBUILD_MINUTES"); s != "" {
		var minutes int
		if _, err := fmt.Sscanf(s, "%d", &minutes); err == nil && minutes > 0 {
			bm25TTL = time.Duration(minutes) * time.Minute
		}
	}
	segmenter := rag.NewGseSegmenter()
	bm25Retriever := rag.NewBM25Retriever(segmenter, bm25TTL).WithSource(knowledgeRepo)

	// 文档处理器仅当 vectorStore 或 storageClient 可用时创建
	var processor *rag.Processor
	if a.vectorStore != nil || a.storageClient != nil {
		procWorkers := 5 // 默认 5 消费者并行
		if s := os.Getenv("COGNIK_AI_PROCESSOR_WORKERS"); s != "" {
			var n int
			if _, err := fmt.Sscanf(s, "%d", &n); err == nil && n > 0 {
				procWorkers = n
			}
		}
		processor = rag.NewProcessor(docParser, chunker, embedder, a.vectorStore, a.storageClient, procWorkers)
		a.processor = processor
	}

	knowledgeService := knowledge.NewKnowledgeService(knowledgeRepo,
		knowledge.WithUserNames(userRepo),
		knowledge.WithChunker(chunker),
		knowledge.WithEmbedder(embedder),
		knowledge.WithVectorStore(a.vectorStore),
		knowledge.WithDocParser(docParser),
		knowledge.WithProcessor(processor),
		knowledge.WithStorage(a.storageClient),
		knowledge.WithAuditWriter(auditService),
		knowledge.WithDefaultEmbeddingModel(cfg.Embedding.Model),
		knowledge.WithOnKBChanged(func(kbID int64) {
			// INDEX.md 重建（从已发布文章生成页目录）
			go knowledge.RebuildKBIndex(knowledgeRepo, kbID, filepath.Join(cfg.Storage.Local.BaseDir, bucket, fmt.Sprintf("kb-%d", kbID)))
		}),
		knowledge.WithMessageNotifier(messageService),
		knowledge.WithMaxUploadSize(int64(cfg.Knowledge.MaxUploadSizeKB)*1024),
		knowledge.WithEmbeddingDimension(cfg.Embedding.Dimension),
		knowledge.WithMaxRetries(envInt("COGNIK_AI_MAX_RETRIES", 3)),
		knowledge.WithRetryBaseDelay(envDuration("COGNIK_AI_RETRY_BASE_DELAY", 30*time.Second)),
	)
	slog.Info("KnowledgeService 已初始化")

	// Agent 基座（事件生产者）。ChatModel + ReAct 循环 + 工具集。
	// LLM 配置从 .env 直接构造(env 是唯一配置源,不入库)。
	agentModelFactory := agent.NewChatModelFactory()
	agentModelFactory.BuildFromEnv(cfg.LLM.BaseURL, cfg.LLM.APIKey, cfg.LLM.Model)

	// Contextual Retrieval：索引时为 chunk 生成 LLM 上下文摘要 prepend，提升检索召回率。
	// 成本特性，默认关闭；启用后由 Processor 复用 agent ChatModel 生成摘要。
	if processor != nil && envStr("COGNIK_AI_CONTEXTUAL_ENABLED", "false") == "true" {
		processor.SetContextualGenerator(rag.NewLLMContextualGenerator(agentModelFactory.GetModel))
		slog.Info("Contextual Retrieval 已启用（索引时 LLM 上下文摘要）")
	}

	// 元数据补全：发布时 type 缺失/非法则 LLM 推断 type/tags（复用 agent ChatModel）。
	knowledgeService.SetMetadataCompleter(knowledge.NewLLMMetadataCompleter(agentModelFactory.GetModel))

	// 深度搜索工具链（降级链：Exa → Tavily → DuckDuckGo 本地兜底）
	var searchBackends []adapter.SearchClient
	if cfg.Search.Exa.APIKey != "" {
		searchBackends = append(searchBackends, adapter.NewExaClient(cfg.Search.Exa.APIKey))
		slog.Info("搜索后端 Exa 已启用（降级链首选）")
	}
	if cfg.Search.Tavily.APIKey != "" {
		searchBackends = append(searchBackends, adapter.NewTavilyClient(cfg.Search.Tavily.APIKey))
		slog.Info("搜索后端 Tavily 已启用（降级链第二）")
	}
	searchBackends = append(searchBackends, adapter.NewDuckDuckGoClient()) // 本地兜底
	searchChain := adapter.NewSearchChain(searchBackends)

	// 页面提取降级链：Firecrawl API → 本地 http.Get 兜底
	var fetchBackends []adapter.FetchClient
	if cfg.Search.Firecrawl.APIKey != "" {
		fetchBackends = append(fetchBackends, adapter.NewFirecrawlClient(cfg.Search.Firecrawl.APIKey))
		slog.Info("提取后端 Firecrawl 已启用")
	}
	fetchBackends = append(fetchBackends, adapter.NewLocalFetchClient()) // 本地兜底
	fetchChain := adapter.NewFetchChain(fetchBackends)

	// 工具装配 + 注册到 ToolRegistry。
	// kb 工具：知识库 CRUD + 纯检索原语封装。
	// memory 工具：记忆 remember/recall/forget/update/list（文件式存储）。
	retrievalK := envInt("COGNIK_AI_RETRIEVAL_K", 30)
	// CRAG 充分性评估器：阈值从 .env 读取（默认 0.40/0.70）。
	confLow := envFloat("COGNIK_AI_CONFIDENCE_THRESHOLD_LOW", 0.40)
	confHigh := envFloat("COGNIK_AI_CONFIDENCE_THRESHOLD_HIGH", 0.70)
	thresholdEval := rag.NewThresholdEvaluator(confLow, confHigh)
	// CRAG 评估器：默认纯阈值（零成本）；LLM 评估启用时仅对 Ambiguous 带二次判定（失败降级阈值）。
	var evaluator rag.SufficiencyEvaluator = thresholdEval
	if envStr("COGNIK_AI_CRAG_LLM_EVAL", "false") == "true" {
		reviewTimeout := envDuration("COGNIK_AI_CRAG_LLM_TIMEOUT", rag.DefaultCRAGReviewTimeout)
		evaluator = rag.NewChainEvaluator(thresholdEval, rag.NewLLMCRAGEvaluator(agentModelFactory.GetModel), reviewTimeout)
		slog.Info("CRAG LLM 评估器已启用（仅 Ambiguous 带）")
	}
	kbStore := agenttools.NewKBStoreImpl(vectorRetriever, bm25Retriever, a.reranker, knowledgeService, retrievalK, evaluator,
		agenttools.WithVectorWait(envDuration("COGNIK_AI_VECTOR_WAIT", agenttools.DefaultVectorWait)))

	// RRF 融合常数 k（可配；k 越小头部得分优势越大，需 eval 验证后再调，默认 30）
	rag.SetRRFK(envInt("COGNIK_AI_RRF_K", 30))
	memoryStore := agenttools.NewFileMemoryStore(cfg.Memory.StorageRoot, cfg.Memory.MemoryMaxLines)

	toolDeps := agenttools.Deps{
		Timeout:     envDuration("COGNIK_AGENT_TOOL_TIMEOUT", 30*time.Second),
		MaxBytes:    int64(envInt("COGNIK_AGENT_TOOL_MAX_BYTES", 65536)),
		SearchChain: searchChain,
		FetchChain:  fetchChain,
		KBStore:     kbStore,
		MemoryStore: memoryStore,
	}
	registry := agent.NewToolRegistry()
	for _, t := range agenttools.Build(toolDeps) {
		registry.Register(t)
	}
	// 门户子 Agent 提供网络调研流程。
	subAgents := map[string]*agent.SubAgent{
		"deep_research": agent.DeepResearchSubAgent,
	}
	registry.Register(agent.NewDispatchSubagentTool(subAgents, agentModelFactory, registry, 3))

	taskRegistry := agent.NewTaskRegistry()

	// 上下文压缩器：六级管线（Tool Result Budget → Snip → Microcompact → HeadAndTail → 去重 → Autocompact），autocompact 用 ChatModel 摘要。
	summarizeFn := agent.NewHistorySummarizer(agentModelFactory.GetModel)
	compressor := agent.NewCompressor(cfg.LLM.MaxTokens,
		agent.WithSummarize(summarizeFn),
		agent.WithSummaryTimeout(envDuration("COGNIK_AGENT_SUMMARY_TIMEOUT", agent.DefaultSummaryTimeout)),
		agent.WithMaxTokens(cfg.LLM.MaxTokens),
	)

	vault := knowledge.VaultConfig{Root: os.Getenv("COGNIK_VAULT_ROOT"), KBID: int64(envInt("COGNIK_VAULT_KB_ID", 0)), UserID: int64(envInt("COGNIK_VAULT_USER_ID", 0)), ReadAgents: os.Getenv("COGNIK_VAULT_AGENTS") == "1", Write: os.Getenv("COGNIK_VAULT_WRITE") == "1"}
	loop := agent.NewLoop(agentModelFactory.GetModel, registry, taskRegistry, 20, 3, "",
		agent.WithKnowledgeCatalog(knowledgeRepo.ListKBNames, vault.Guidance), agent.WithCompressor(compressor))
	agentRunner := agent.NewAgentRunner(loop).WithTurnLimits(
		max(1, envInt("COGNIK_AGENT_INPUT_TOKEN_LIMIT", 120000)),
		max(1, envInt("COGNIK_AGENT_TOOL_CALL_LIMIT", 24)),
	)
	slog.Info("Agent 基座已初始化（自建 Loop + 统一工具接口 + SubAgent 异步派发 + 六级上下文压缩 + 记忆提取）")

	genHub := runtime.NewGateway[session.StreamEvent](func(e session.StreamEvent, seq int) session.StreamEvent {
		e.Seq = seq
		return e
	})
	slog.Info("Gateway 网关已初始化")

	// Agent 对话数据存储（SQLite，与业务 PostgreSQL 隔离）
	agentDBPath := envStr("COGNIK_AGENT_DB", filepath.Join(cfg.DataRoot, "agent.db"))
	agentStore, err := store.NewSQLiteStore(agentDBPath)
	if err != nil {
		return nil, fmt.Errorf("创建 Agent SQLite 存储失败: %w", err)
	}
	slog.Info("Agent SQLite 存储已初始化", "path", agentDBPath)
	dashboardService := dashboard.NewDashboardService(dashboard.NewDashboardRepo(db).WithChatStore(agentStore))

	// 会话结束提取器：会话删除时扫描 session 记忆 → LLM 提取 → 写入 global。
	// 会话提取器已构建独立指令，不再套用对话历史摘要模板。
	sessionExtractor := agent.NewSessionExtractor(memoryStore, func(ctx context.Context, msgs []*llm.Message) (string, error) {
		m := agentModelFactory.GetModel()
		if m == nil {
			return "", fmt.Errorf("ChatModel 未初始化")
		}
		resp, err := m.Generate(ctx, msgs)
		if err != nil {
			return "", err
		}
		return resp.Content, nil
	})

	// 按已完成回复运行后台记忆提取与账户复盘。
	extractMemories := agent.NewExtractMemoriesAgent(memoryStore, agentModelFactory.GetModel)
	accountReview := agent.NewAutoDream(cfg.Memory.StorageRoot, memoryStore, agentModelFactory.GetModel,
		envDuration("COGNIK_MEMORY_REVIEW_INTERVAL", 24*time.Hour), envInt("COGNIK_MEMORY_REVIEW_MIN_SESSIONS", 5))

	ticketService := ticket.NewTicketService(ticketRepo, auditService, txManager, messageService, knowledgeService, nil)
	turboMode := sysconfig.NewTurboMode(db, auditService)
	turboDiscovery := turbo.NewDiscovery(db, turboMode, ticketService, agentModelFactory.GetModel)
	turboResearch := turbo.NewResearcher(db, turboMode, ticketService, knowledgeService, searchChain, adapter.NewLocalFetchClient(), agentModelFactory.GetModel)
	turboCurator := turbo.NewCurator(db, turboMode, ticketService, knowledgeService, agentModelFactory.GetModel)
	turbo.ConnectWorkers(turboDiscovery, turboResearch, turboCurator)
	chatService := session.NewChatService(agentStore, agentRunner, genHub,
		session.WithHistoryLimit(cfg.AI.MaxHistoryMessages),
		session.WithLibraryAccess(knowledgeService.CheckLibrary), session.WithKnowledgeGapRecorder(turboDiscovery.RecordGap),
		session.WithSessionEndHook(sessionExtractor.Extract),
		session.WithTurnMemory(func(ctx context.Context, sessionID string, replyID int64, question, answer string) error {
			if err := extractMemories.Extract(ctx, sessionID, replyID, question, answer); err != nil {
				return err
			}
			if err := accountReview.MaybeConsolidate(ctx); err != nil {
				slog.Warn("账户记忆复盘失败", "thread_id", sessionID, "error", err)
			}
			return nil
		}),
		session.WithResumeAccessCheck(func(ctx context.Context, userID int64, authSessionID string) error {
			status, _, err := userRepo.GetAccess(ctx, userID, authSessionID)
			if err != nil {
				return err
			}
			if status != model.StatusActive {
				return fmt.Errorf("账号不可用")
			}
			return nil
		}),
	)
	slog.Info("ChatService 已初始化（含账户记忆提取）")

	// 工单闭环：knowledge 可在上传/元数据补全时调 ticketService 提复核工单（setter 注入解决初始化顺序）
	knowledgeService.SetTicketCreator(ticketService)

	// 恢复已保存执行断点的回复，并结束其余中断回复。
	if err := chatService.CleanupStale(context.Background()); err != nil {
		slog.Warn("恢复中断回复失败", "error", err)
	}

	// ConfigReloader：.env 变更后热重建 LLM/Embedding 客户端（原子替换，零锁读）。
	// LLM 走 ChatModelFactory.BuildFromEnv（atomic.Store）；Embedding 走 embedder.SetClient（atomic.Pointer）。
	reloadClients := func(newCfg *config.AppConfig) {
		agentModelFactory.BuildFromEnv(newCfg.LLM.BaseURL, newCfg.LLM.APIKey, newCfg.LLM.Model)
		eb := newCfg.EmbeddingEndpoint()
		ek := newCfg.Embedding.APIKey
		if ek == "" {
			ek = newCfg.LLM.APIKey
		}
		et := newCfg.Embedding.Timeout
		if et <= 0 {
			et = 30 * time.Second
		}
		embedder.SetClient(adapter.NewOpenAIEmbeddingClient(eb, ek, newCfg.Embedding.Model, newCfg.Embedding.Dimension, et))
		slog.Info("配置热重建完成", "llm_model", newCfg.LLM.Model, "embedding_model", newCfg.Embedding.Model)
	}

	// 6. Handler 层
	configHandler := sysconfig.NewConfigHandler(cfg, db, auditService, reloadClients, turboMode)
	handlers := &router.Handlers{
		Auth:      auth.NewAuthHandler(a.authService),
		User:      account.NewUserHandler(userService),
		Role:      role.NewRoleHandler(roleService),
		Ticket:    ticket.NewTicketHandler(ticketService),
		Knowledge: knowledge.NewKnowledgeHandler(knowledgeService),
		Chat:      session.NewChatHandler(chatService),
		Message:   message.NewMessageHandler(messageService),
		Dashboard: dashboard.NewDashboardHandler(dashboardService),
		Audit:     audit.NewAuditHandler(auditService),
		Config:    configHandler,
	}

	// 7. 调度器
	scheduler := runtime.NewScheduler(ticketService)
	a.workers = []func(context.Context){
		func(ctx context.Context) {
			scheduler.Start(ctx)
			<-ctx.Done()
			scheduler.Stop()
		},
		turboDiscovery.Run,
		turboResearch.Run,
		turboResearch.RunSourceChecks,
		turboCurator.RunRevisions,
		knowledgeService.RunRevisionFileCleanup,
		knowledgeService.VaultWorker(vault),
		turboCurator.Run,
		func(ctx context.Context) { configHandler.WatchRuntimeEnv(ctx, 2*time.Second) },
		func(ctx context.Context) { chatService.RunMemoryJobs(ctx, 2*time.Second) },
		func(ctx context.Context) { knowledgeService.StartRetryScanner(ctx, cfg.Memory.IngestPollInterval) },
	}
	if cfg.Storage.Driver != "minio" && a.storageClient != nil {
		dir := filepath.Join(cfg.Storage.Local.BaseDir, bucket, "image")
		a.workers = append(a.workers, func(ctx context.Context) { knowledgeRepo.RunImageAudit(ctx, dir) })
	}

	// 8. HTTP Server
	r := router.Setup(cfg, userRepo, handlers, func() error {
		sqlDB, err := db.DB()
		if err != nil {
			return err
		}
		return sqlDB.Ping()
	})
	if metricsToken := strings.TrimSpace(os.Getenv("COGNIK_METRICS_TOKEN")); metricsToken != "" {
		r.GET("/metrics", gin.WrapF(metrics.Handler(metricsToken)))
	}

	readTimeout := cfg.Server.ReadTimeout
	if readTimeout <= 0 {
		readTimeout = 15 * time.Second
	}
	writeTimeout := cfg.Server.WriteTimeout
	if writeTimeout <= 0 {
		writeTimeout = 300 * time.Second
	}
	idleTimeout := cfg.Server.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = 60 * time.Second
	}

	a.server = &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:      r,
		ReadTimeout:  readTimeout,
		WriteTimeout: writeTimeout,
		IdleTimeout:  idleTimeout,
	}

	return a, nil
}

// run 先取得监听端口，再启动后台任务。运行错误由 main 转为非零退出码。
func (a *app) run(parent context.Context) error {
	defer a.closeComponents()
	listener, err := (&net.ListenConfig{}).Listen(parent, "tcp", a.server.Addr)
	if err != nil {
		return fmt.Errorf("HTTP 服务监听失败: %w", err)
	}
	return a.serve(parent, listener)
}

func (a *app) serve(parent context.Context, listener net.Listener) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var workers sync.WaitGroup
	for _, worker := range a.workers {
		workers.Go(func() { worker(ctx) })
	}
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- a.server.Serve(listener)
	}()
	slog.Info("HTTP 服务已监听", "addr", listener.Addr())

	var result error
	select {
	case <-parent.Done():
		slog.Info("收到退出信号，开始关闭服务")
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			result = fmt.Errorf("HTTP 服务异常退出: %w", err)
		}
	}
	cancel()

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := a.server.Shutdown(shutdownCtx); err != nil {
		result = errors.Join(result, fmt.Errorf("HTTP 服务关闭失败: %w", err), a.server.Close())
	}
	workersDone := make(chan struct{})
	go func() {
		workers.Wait()
		close(workersDone)
	}()
	select {
	case <-workersDone:
	case <-shutdownCtx.Done():
		result = errors.Join(result, fmt.Errorf("后台任务关闭超时: %w", shutdownCtx.Err()))
	}
	return result
}

// closeComponents 释放装配阶段已启动的组件，包括监听失败的情况。
func (a *app) closeComponents() {
	if a.authService != nil {
		a.authService.Shutdown()
	}
	if a.processor != nil {
		a.processor.Stop()
	}
	if r, ok := a.reranker.(*adapter.SubprocessReranker); ok {
		if err := r.Close(); err != nil {
			slog.Warn("关闭 rerank 子进程失败", "error", err)
		}
	}

	slog.Info("Cognik 服务已停止")
	if a.logCleanup != nil {
		a.logCleanup()
	}
}

// maskKey 脱敏 API key 前缀。
func maskKey(k string) string {
	if len(k) <= 8 {
		return "***"
	}
	return k[:8] + "..."
}

// envStr 读取环境变量字符串，空则用默认值。
func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envDuration 读取环境变量 Duration，空则用默认值。
func envDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

// envInt 读取环境变量整数，空则用默认值。
func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return def
}

// envFloat 读取环境变量浮点数，空则用默认值。
func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}
