// Package rag 实现自建 RAG 检索引擎。
//
// processor.go 实现文档异步处理与关闭恢复。
package rag

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"cognik/internal/infra/adapter"
	"cognik/internal/infra/storage"
	"cognik/internal/parser"
	"cognik/internal/shared/pkg/pathutil"
)

// defaultTaskTimeout 单个任务最大处理时长（5 分钟），与 embedding HTTP 超时一致。
const defaultTaskTimeout = 5 * time.Minute

// ErrProcessQueueFull 表示任务尚未入队，可在有空位后再次提交。
var ErrProcessQueueFull = errors.New("处理队列已满")

// =============================================================================
// ProcessTask — 处理任务
// =============================================================================

// ProcessTask 单个文档处理任务。支持存储路径（Bucket/Key/FileType）或纯文本（Content）。
// EmbeddingModel 为空时回退全局默认模型。
type ProcessTask struct {
	AllowsEmbedding func(context.Context, int64) (bool, error)             `json:"-"`
	ArticleID       int64                                                  `json:"article_id"`
	KBID            int64                                                  `json:"kb_id"`
	Content         string                                                 `json:"content"`
	Bucket          string                                                 `json:"bucket"`
	Key             string                                                 `json:"key"`
	FileType        string                                                 `json:"file_type"`
	EmbeddingModel  string                                                 `json:"embedding_model"` // KB 绑定模型，空则回退全局默认
	OnStatusChange  func(articleID int64, status, errMsg string)           `json:"-"`
	Advance         func(ctx context.Context, status string) (bool, error) `json:"-"` // 写入处理阶段并确认任务仍是当前版本
	OnInterrupted   func(articleID int64)                                  `json:"-"` // 关闭时为当前处理版本安排恢复
	// Finalize 原子提交向量、正文字符数和处理终态。非 nil 时替换默认 ReplaceVectors。
	// 为 nil 时走无事务路径：ReplaceVectors+completed 独立提交（benchmark 等无事务场景）。
	Finalize func(ctx context.Context, articleID int64, wordCount int, chunks []adapter.VectorChunk) error `json:"-"`
}

// =============================================================================
// Processor — 异步文档处理器
// =============================================================================

// Processor 管理文档处理的 goroutine pool。
type Processor struct {
	parser        *parser.Parser
	chunker       TextChunker
	embedder      TextEmbedder
	store         adapter.VectorStore
	storage       storage.StorageClient
	contextualGen ContextualGenerator // Contextual Retrieval（nil 时跳过）

	taskCh chan ProcessTask
	wg     sync.WaitGroup
	ctx    context.Context
	cancel context.CancelFunc

	queueMu sync.Mutex // 提交和关闭队列必须串行
	stopped bool
}

// SetContextualGenerator 注入 Contextual Retrieval 生成器（索引时为 chunk 生成上下文摘要）。
func (p *Processor) SetContextualGenerator(gen ContextualGenerator) {
	p.contextualGen = gen
}

// NewProcessor 创建文档处理器实例。storage 为 nil 时降级到 Content 模式。
func NewProcessor(parser *parser.Parser, chunker TextChunker, embedder TextEmbedder, store adapter.VectorStore, storage storage.StorageClient, poolSize int) *Processor {
	if poolSize <= 0 {
		poolSize = 5 // 默认 5 消费者并行，COGNIK_AI_PROCESSOR_WORKERS 可覆盖
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &Processor{
		parser:   parser,
		chunker:  chunker,
		embedder: embedder,
		store:    store,
		storage:  storage,
		taskCh:   make(chan ProcessTask, 100),
		ctx:      ctx,
		cancel:   cancel,
	}

	for i := 0; i < poolSize; i++ {
		p.wg.Add(1)
		go p.worker(i)
	}
	return p
}

// Submit 提交处理任务（非阻塞）。Stop 后或队列满时返回错误。
func (p *Processor) Submit(task ProcessTask) error {
	p.queueMu.Lock()
	if p.stopped {
		p.queueMu.Unlock()
		p.interrupt(task)
		return fmt.Errorf("处理器已关闭")
	}
	select {
	case p.taskCh <- task:
		p.queueMu.Unlock()
		return nil
	default:
		p.queueMu.Unlock()
		return ErrProcessQueueFull
	}
}

// FreeQueueSlots 供扫描器估算本轮可提交数量，Submit 仍会检查实际容量。
func (p *Processor) FreeQueueSlots() int {
	if p.ctx.Err() != nil {
		return 0
	}
	return cap(p.taskCh) - len(p.taskCh)
}

// Stop 停止接收新任务，取消在途处理并等待已接收任务写回状态。
func (p *Processor) Stop() {
	p.queueMu.Lock()
	if !p.stopped {
		p.stopped = true
		p.cancel()
		close(p.taskCh)
	}
	p.queueMu.Unlock()
	p.wg.Wait()
}

// worker 处理任务循环，内置 panic recovery，每任务派生独立超时 context。
func (p *Processor) worker(id int) {
	defer p.wg.Done()

	for task := range p.taskCh {
		p.processWithRecovery(id, task)
	}
}

// processWithRecovery 带 panic recovery 的任务处理包装。
func (p *Processor) processWithRecovery(workerID int, task ProcessTask) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("文档处理 worker panic，已恢复",
				"worker_id", workerID,
				"article_id", task.ArticleID,
				"panic", r,
			)
			p.fail(task, fmt.Sprintf("内部错误：%v", r))
		}
	}()

	if p.ctx.Err() != nil {
		p.interrupt(task)
		return
	}
	// 派生带超时的子 context，防止单个任务卡住永久占用 worker
	ctx, cancel := context.WithTimeout(p.ctx, defaultTaskTimeout)
	defer cancel()

	p.processTask(ctx, task)
}

// chunkWithHash 分块文本及其 SHA256 哈希。
type chunkWithHash struct {
	text string
	hash string
}

// resolveContent 获取任务正文——从存储下载文章 .md 文件并解析。
func (p *Processor) resolveContent(ctx context.Context, task ProcessTask) (string, error) {
	if task.Bucket == "" || task.Key == "" {
		return task.Content, nil
	}
	if p.storage == nil {
		return "", fmt.Errorf("StorageClient 未初始化")
	}
	// task.Key 为完整 .md 文件路径（如 kb-1/draft/article-2.md），拆出 dir 与 filename 单文件下载
	dir, filename := pathutil.SplitFileKey(task.Key)
	reader, err := p.storage.DownloadFile(ctx, task.Bucket, dir, filename)
	if err != nil {
		return "", fmt.Errorf("下载文章文件失败: %w", err)
	}
	defer reader.Close()

	fileType := task.FileType
	if fileType == "" {
		fileType = "md"
	}
	result, err := p.parser.ParseContext(ctx, reader, fileType)
	if err != nil {
		return "", err
	}
	return result.Markdown, nil
}

// loadOldEmbeddings 查询旧分块 snapshot，构建 hash→向量映射以复用未变 chunk。
func (p *Processor) loadOldEmbeddings(ctx context.Context, articleID int64, model string) map[string][]float32 {
	old := map[string][]float32{}
	if model == "" {
		return old
	}
	snapshots, err := p.store.GetChunkSnapshots(ctx, articleID)
	if err != nil {
		slog.Warn("查询旧分块快照失败，回退到全量 embedding", "article_id", articleID, "error", err)
		return old
	}
	for _, ss := range snapshots {
		if ss.EmbeddingModel != model || ss.ChunkHash == "" || ss.EmbeddingText == "" {
			continue
		}
		emb, err := adapter.ParsePgVectorText(ss.EmbeddingText)
		if err != nil {
			slog.Warn("解析旧 embedding 失败，跳过该分块", "article_id", articleID, "chunk_hash", ss.ChunkHash, "error", err)
			continue
		}
		old[ss.ChunkHash] = emb
	}
	return old
}

// computeHashes 为分块计算跨文章唯一的 SHA256 哈希。
func computeHashes(articleID int64, chunks []string) []chunkWithHash {
	result := make([]chunkWithHash, len(chunks))
	for i, c := range chunks {
		result[i] = chunkWithHash{text: c, hash: fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d:%s", articleID, c))))}
	}
	return result
}

// PrepareRevision 复用正常分块和增量向量流程，候选版本只在内存中准备，提交由调用方负责。
func (p *Processor) PrepareRevision(ctx context.Context, articleID, kbID int64, content, model string, allow func(context.Context, int64) (bool, error)) (int, []adapter.VectorChunk, error) {
	var words int
	var chunks []adapter.VectorChunk
	var failure error
	p.processTask(ctx, ProcessTask{
		ArticleID: articleID, KBID: kbID, Content: content, FileType: "txt", EmbeddingModel: model, AllowsEmbedding: allow,
		OnStatusChange: func(_ int64, status, message string) {
			if status == "failed" {
				failure = errors.New(message)
			}
		},
		Finalize: func(_ context.Context, _ int64, count int, prepared []adapter.VectorChunk) error {
			words, chunks = count, prepared
			return nil
		},
	})
	if failure != nil {
		return 0, nil, failure
	}
	if len(chunks) == 0 {
		return 0, nil, errors.New("修订索引为空")
	}
	return words, chunks, nil
}

// processTask 处理单个文档的完整流程：获取正文 → 分块 → 增量 embedding → 写入 pgvector。
func (p *Processor) processTask(ctx context.Context, task ProcessTask) {
	articleID := task.ArticleID

	// 1. 获取正文
	if !p.advance(ctx, task, "parsing") {
		return
	}
	content, err := p.resolveContent(ctx, task)
	if err != nil {
		p.fail(task, err.Error())
		return
	}
	if strings.TrimSpace(content) == "" {
		p.fail(task, "文档内容为空")
		return
	}

	// 1.5 剥离 frontmatter：仅对正文（# 标题 + body）分块，frontmatter 元数据不参与向量
	chunkContent := StripFrontmatter(content)
	if strings.TrimSpace(chunkContent) == "" {
		// frontmatter 后无正文（异常情况），回退到原 content
		chunkContent = content
	}

	// 2. 分块
	if !p.advance(ctx, task, "chunking") {
		return
	}
	chunks := p.chunker.Split(chunkContent)
	if len(chunks) == 0 {
		p.fail(task, "分块结果为空")
		return
	}

	// 任务未绑定模型时，将实际默认模型写入分块，供检索和后续复用校验。
	embeddingModel := task.EmbeddingModel
	textOnly := p.embedder == nil
	if embedder, ok := p.embedder.(interface{ DefaultModel() string }); ok {
		active := embedder.DefaultModel()
		textOnly = active == ""
		if embeddingModel == "" {
			embeddingModel = active
		}
	}
	if !textOnly && task.AllowsEmbedding != nil {
		allowed, err := task.AllowsEmbedding(ctx, task.KBID)
		if err != nil {
			p.fail(task, "读取知识库检索模式失败: "+err.Error())
			return
		}
		textOnly = !allowed
	}
	if textOnly {
		embeddingModel = ""
	}
	// Contextual Retrieval：为每个 chunk 生成 LLM 上下文摘要 prepend，提升检索召回率
	if !textOnly && p.contextualGen != nil {
		if !p.advance(ctx, task, "contextual") {
			return
		}
		chunks = GenerateContextualPrefixes(ctx, p.contextualGen, chunkContent, chunks)
	}

	// 3. 增量比对：计算 hash → 分离需 embedding 的变更分块
	var vectorsByHash map[string][]float32
	if !textOnly {
		vectorsByHash = p.loadOldEmbeddings(ctx, articleID, embeddingModel)
	}
	allChunks := computeHashes(articleID, chunks)

	var changedHashes []string
	var changedTexts []string
	if !textOnly {
		for _, ch := range allChunks {
			if _, exists := vectorsByHash[ch.hash]; exists {
				continue
			}
			// 同一文章的相同分块共享向量，每个分块仍分别保留正文和位置。
			vectorsByHash[ch.hash] = nil
			changedHashes = append(changedHashes, ch.hash)
			changedTexts = append(changedTexts, ch.text)
		}
	}
	// 4. Embedding（仅变更分块）
	if len(changedTexts) > 0 {
		if !p.advance(ctx, task, "embedding") {
			return
		}
		newVectors, _, err := p.embedder.Embed(ctx, changedTexts, embeddingModel)
		if err != nil {
			p.fail(task, fmt.Sprintf("embedding 失败: %v", err))
			return
		}
		if len(newVectors) != len(changedTexts) {
			p.fail(task, fmt.Sprintf("embedding 数量不匹配: 期望 %d, 实际 %d", len(changedTexts), len(newVectors)))
			return
		}
		for i, hash := range changedHashes {
			vectorsByHash[hash] = newVectors[i]
		}
		slog.Debug("增量 embedding", "article_id", articleID, "total", len(chunks), "submitted", len(changedTexts))
	} else if !textOnly {
		slog.Debug("全部 chunk 未变更，跳过 embedding", "article_id", articleID, "total", len(chunks))
	}

	// 5. 写入 pgvector
	if !p.advance(ctx, task, "indexing") {
		return
	}
	vc := make([]adapter.VectorChunk, len(chunks))
	for i, ch := range allChunks {
		emb := vectorsByHash[ch.hash]
		if !textOnly && len(emb) == 0 {
			p.fail(task, fmt.Sprintf("chunk %d (%s) 无可用 embedding", i, ch.hash[:16]))
			return
		}
		vc[i] = adapter.VectorChunk{
			ArticleID: articleID, KBID: task.KBID, Content: ch.text, ChunkIndex: i,
			Embedding: emb, EmbeddingModel: embeddingModel,
			VectorDimension: len(emb), ChunkHash: ch.hash,
		}
	}
	if task.Finalize != nil {
		// 原子提交：向量写入 + process_status='completed' 在调用方事务内一起提交或回滚。
		if err := task.Finalize(ctx, articleID, utf8.RuneCountInString(chunkContent), vc); err != nil {
			p.fail(task, fmt.Sprintf("写入向量失败: %v", err))
			return
		}
		// post-commit 副作用（MinIO 文件移动/BM25 重建）非 DB 操作，不参与事务。
		// 向量+终态已 durable，此处 panic 不得改写为 failed——内层 recover 吞掉仅记日志。
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("post-commit 副作用 panic（终态已提交，保持 completed）",
						"article_id", articleID, "panic", r)
				}
			}()
			p.updateStatus(task, "completed", "")
		}()
	} else {
		// 无事务路径：向量与状态独立提交（benchmark 等无事务场景）。
		if err := p.store.ReplaceVectors(ctx, articleID, vc); err != nil {
			p.fail(task, fmt.Sprintf("写入向量失败: %v", err))
			return
		}
		p.updateStatus(task, "completed", "")
	}
}

// advance 进入下一处理阶段前检查版本，过期任务由当前领用者接续。
func (p *Processor) advance(ctx context.Context, task ProcessTask, status string) bool {
	if err := ctx.Err(); err != nil {
		p.fail(task, "任务已取消: "+err.Error())
		return false
	}
	if task.Advance == nil {
		p.updateStatus(task, status, "")
		return true
	}
	current, err := task.Advance(ctx, status)
	if err != nil {
		p.fail(task, "登记处理阶段失败: "+err.Error())
		return false
	}
	return current
}

// fail 区分服务主动关闭与单次处理故障。
func (p *Processor) fail(task ProcessTask, message string) {
	if p.ctx.Err() != nil {
		p.interrupt(task)
		return
	}
	p.updateStatus(task, "failed", message)
}

func (p *Processor) interrupt(task ProcessTask) {
	if task.OnInterrupted != nil {
		task.OnInterrupted(task.ArticleID)
		return
	}
	p.updateStatus(task, "failed", "索引处理器已关闭")
}

// updateStatus 更新处理状态（通过回调）。
func (p *Processor) updateStatus(task ProcessTask, status, errMsg string) {
	if task.OnStatusChange != nil {
		task.OnStatusChange(task.ArticleID, status, errMsg)
	}
}
