// Package adapter 提供外部服务的适配层。
package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
)

// =============================================================================
// 接口定义
// =============================================================================

// Reranker 定义 cross-encoder 重排序接口，解耦实现细节。
type Reranker interface {
	// Rerank 对候选 passages 按与 query 的相关性重新排序。
	//
	// 返回按分数降序排列的 passage ID 序列及对应分数。
	// 调用失败时 Pipeline 降级为原始排序。
	Rerank(ctx context.Context, query string, passages []RerankPassage) (*RerankResult, error)
}

// =============================================================================
// 请求/响应类型
// =============================================================================

// RerankPassage 候选文档片段。
type RerankPassage struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
}

// RerankResult 重排序结果。
type RerankResult struct {
	Order  []int     `json:"order"`  // 按分数降序的 passage ID
	Scores []float64 `json:"scores"` // 对应相关性分数（[0,1]）
}

// =============================================================================
// 子进程实现
// =============================================================================

// SubprocessReranker 通过子进程调用 Python cross-encoder 推理。
// 通信协议为 stdin/stdout JSON Lines；每次只提交一个请求，与 Python 的串行推理一致。
// 子进程崩溃时通知等待请求返回错误，调用方降级为原始排序。
type SubprocessReranker struct {
	mu        sync.Mutex // 保护当前子进程及停止与重启的交接
	process   *rerankProcess
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// rerankProcess 将请求绑定到当次启动的子进程，避免重启后误投旧请求。
type rerankProcess struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   io.ReadCloser
	requests chan *rerankWrite
	done     chan struct{}
	mu       sync.Mutex
	pending  *rerankWrite
	reqSeq   atomic.Uint64
}

type rerankWrite struct {
	ctx      context.Context
	id       string
	body     []byte
	response chan rerankResponse
	finished chan struct{}
}

const rerankTimeout = 30 * time.Second

// rerankRequest JSON Lines 输入格式。
type rerankRequest struct {
	ReqID    string          `json:"req_id"`
	Query    string          `json:"query"`
	Passages []RerankPassage `json:"passages"`
}

// rerankResponse JSON Lines 输出格式。
type rerankResponse struct {
	ReqID   string    `json:"req_id"`
	Order   []int     `json:"order"`
	Scores  []float64 `json:"scores"`
	Skipped bool      `json:"skipped,omitempty"`
	Error   string    `json:"error,omitempty"`
}

// NewSubprocessReranker 创建并启动 Python 推理子进程，启动失败返回 nil。
func NewSubprocessReranker(pythonPath, scriptPath string) *SubprocessReranker {
	r, err := newSubprocessReranker(func() *exec.Cmd {
		cmd := exec.Command(pythonPath, "-u", scriptPath)
		cmd.Stderr = os.Stderr
		return cmd
	}, 3*time.Second)
	if err != nil {
		slog.Error("rerank 子进程启动失败，重排序将降级跳过", "error", err)
		return nil
	}
	slog.Info("rerank 子进程已启动", "python", pythonPath, "script", scriptPath)
	return r
}

func newSubprocessReranker(command func() *exec.Cmd, retryDelay time.Duration) (*SubprocessReranker, error) {
	process, err := startRerankProcess(command())
	if err != nil {
		return nil, err
	}
	r := &SubprocessReranker{process: process, stop: make(chan struct{}), done: make(chan struct{})}
	go r.supervise(process, command, retryDelay)
	return r, nil
}

// startRerankProcess 准备一组专属管道。失败时关闭已经创建的管道。
func startRerankProcess(cmd *exec.Cmd) (*rerankProcess, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 stdin 管道失败: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("创建 stdout 管道失败: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("启动子进程失败: %w", err)
	}
	return &rerankProcess{cmd: cmd, stdin: stdin, stdout: stdout,
		requests: make(chan *rerankWrite), done: make(chan struct{})}, nil
}

// readStdout 读取子进程 stdout，解析 JSON Lines 并路由到等待的请求。
func (p *rerankProcess) readStdout() error {
	scanner := bufio.NewScanner(p.stdout)
	scanner.Buffer(nil, 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		var resp rerankResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			slog.Warn("rerank 子进程返回无效响应")
			continue
		}

		p.mu.Lock()
		req := p.pending
		if req == nil || req.id != resp.ReqID {
			p.mu.Unlock()
			continue
		}
		p.pending = nil
		p.mu.Unlock()

		req.response <- resp
		close(req.finished)
	}
	return scanner.Err()
}

// writeRequests 只在上一条推理完成后接收下一条请求，排队可由调用方取消。
func (p *rerankProcess) writeRequests(stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case <-p.done:
			return
		case req := <-p.requests:
			if !p.writeRequest(stop, req, rerankTimeout) {
				return
			}
		}
	}
}

// writeRequest 提交仍有效的请求。提交后即使调用方取消，也要等子进程释放推理位置。
func (p *rerankProcess) writeRequest(stop <-chan struct{}, req *rerankWrite, timeout time.Duration) bool {
	if req.ctx.Err() != nil {
		return true
	}
	p.mu.Lock()
	p.pending = req
	p.mu.Unlock()

	// 子进程无响应时回收整个进程，解除输送管道阻塞，由监督循环重启。
	watchdog := time.AfterFunc(timeout, func() { _ = p.cmd.Process.Kill() })
	defer watchdog.Stop()
	if _, err := p.stdin.Write(req.body); err != nil {
		select {
		case <-stop:
		default:
			_ = p.cmd.Process.Kill()
		}
		return false
	}
	select {
	case <-stop:
		return false
	case <-p.done:
		return false
	case <-req.finished:
		return true
	}
}

// supervise 只有异常退出才准备重启。读取完响应后再回收进程。
func (r *SubprocessReranker) supervise(process *rerankProcess, command func() *exec.Cmd, retryDelay time.Duration) {
	defer close(r.done)
	for {
		writesDone := make(chan struct{})
		go func(p *rerankProcess) {
			defer close(writesDone)
			p.writeRequests(r.stop)
		}(process)
		if err := process.readStdout(); err != nil {
			_ = process.cmd.Process.Kill()
			slog.Warn("读取 rerank 子进程输出失败", "error", err)
		}
		err := process.cmd.Wait()
		close(process.done)
		<-writesDone
		r.mu.Lock()
		r.process = nil
		r.mu.Unlock()
		if !r.waitBeforeRestart(retryDelay, err) {
			return
		}
		r.mu.Lock()
		select {
		case <-r.stop:
			r.mu.Unlock()
			return
		default:
		}
		process, err = startRerankProcess(command())
		r.process = process
		r.mu.Unlock()
		if err != nil {
			slog.Error("rerank 子进程重启失败", "error", err)
			return
		}
		slog.Info("rerank 子进程已自动重启")
	}
}

func (r *SubprocessReranker) waitBeforeRestart(delay time.Duration, exitErr error) bool {
	select {
	case <-r.stop:
		return false
	default:
	}
	slog.Warn("rerank 子进程已退出，将自动重启", "error", exitErr)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-r.stop:
		return false
	case <-timer.C:
		return true
	}
}

// Rerank 执行重排序，ctx 取消/超时返回错误供调用方降级。
func (r *SubprocessReranker) Rerank(ctx context.Context, query string, passages []RerankPassage) (*RerankResult, error) {
	if r == nil || len(passages) == 0 {
		return nil, nil // 降级：返回 nil 让调用方用原排序
	}
	r.mu.Lock()
	process := r.process
	r.mu.Unlock()
	if process == nil {
		return nil, nil
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, rerankTimeout)
	defer cancel()
	reqID := fmt.Sprint(process.reqSeq.Add(1))

	req := rerankRequest{
		ReqID:    reqID,
		Query:    query,
		Passages: passages,
	}
	reqJSON, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("序列化 rerank 请求失败: %w", err)
	}
	write := &rerankWrite{
		id: reqID, ctx: timeoutCtx, body: append(reqJSON, '\n'),
		response: make(chan rerankResponse, 1), finished: make(chan struct{}),
	}

	select {
	case <-r.stop:
		return nil, nil
	case <-process.done:
		return nil, fmt.Errorf("rerank 子进程已退出")
	case <-timeoutCtx.Done():
		return nil, timeoutCtx.Err()
	case process.requests <- write:
	}

	var resp rerankResponse
	select {
	case <-r.stop:
		return nil, nil
	case <-timeoutCtx.Done():
		return nil, timeoutCtx.Err()
	case <-process.done:
		// 子进程可能在最终响应已经入队后正常退出。
		select {
		case resp = <-write.response:
		default:
			return nil, fmt.Errorf("rerank 子进程已退出")
		}
	case resp = <-write.response:
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("rerank 子进程错误: %s", resp.Error)
	}
	if resp.Skipped {
		return nil, nil
	}
	return &RerankResult{Order: resp.Order, Scores: resp.Scores}, nil
}

// Close 先停止重启与新请求，关闭 stdin 等待退出，超时后终止子进程。
func (r *SubprocessReranker) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		r.mu.Lock()
		close(r.stop)
		process := r.process
		r.mu.Unlock()
		if process != nil {
			go func() { _ = process.stdin.Close() }()
		}
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		select {
		case <-r.done:
			return
		case <-timer.C:
		}
		if process != nil {
			_ = process.cmd.Process.Kill()
		}
		timer.Reset(2 * time.Second)
		select {
		case <-r.done:
		case <-timer.C:
			r.closeErr = fmt.Errorf("关闭 rerank 子进程超时")
		}
	})
	return r.closeErr
}
