// Package adapter 使用受控子进程验证重排管道的恢复与关闭。
package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

// TestRerankChildProcess 在独立进程中模拟 JSON Lines 服务、崩溃或阻塞。
func TestRerankChildProcess(t *testing.T) {
	mode := os.Getenv("COGNIK_TEST_RERANK_CHILD")
	if mode == "" {
		return
	}
	if mode == "blocked" {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var req rerankRequest
		if json.Unmarshal(scanner.Bytes(), &req) != nil {
			os.Exit(2)
		}
		if mode == "crash" {
			os.Exit(1)
		}
		reply := rerankResponse{ReqID: req.ReqID, Order: []int{req.Passages[0].ID}, Scores: []float64{0.75}}
		if mode == "skip" {
			reply = rerankResponse{ReqID: req.ReqID, Skipped: true}
		}
		if err := json.NewEncoder(os.Stdout).Encode(reply); err != nil {
			os.Exit(3)
		}
	}
	os.Exit(0)
}

func TestRerankSkipsUnsupportedInputWithoutScore(t *testing.T) {
	r, err := newSubprocessReranker(func() *exec.Cmd { return rerankChildCommand("skip") }, time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	result, err := r.Rerank(t.Context(), "中文查询", []RerankPassage{{Text: "已有候选"}})
	require.NoError(t, err)
	require.Nil(t, result)
}

func rerankChildCommand(mode string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestRerankChildProcess$")
	cmd.Env = append(os.Environ(), "COGNIK_TEST_RERANK_CHILD="+mode)
	return cmd
}

func TestRerankRestartsAfterCrashAndStopsOnClose(t *testing.T) {
	var starts atomic.Int32
	r, err := newSubprocessReranker(func() *exec.Cmd {
		if starts.Add(1) == 1 {
			return rerankChildCommand("crash")
		}
		return rerankChildCommand("healthy")
	}, 30*time.Millisecond)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	passages := []RerankPassage{{ID: 7, Text: "验证重排结果"}}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	_, err = r.Rerank(ctx, "首次调用", passages)
	require.ErrorContains(t, err, "子进程已退出")
	require.Eventually(t, func() bool {
		reqCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		got, err := r.Rerank(reqCtx, "重启后的调用", passages)
		return err == nil && got != nil && len(got.Order) == 1 && got.Order[0] == 7 && got.Scores[0] == 0.75
	}, 3*time.Second, 25*time.Millisecond)
	require.NoError(t, r.Close())
	require.EqualValues(t, 2, starts.Load())
	result, err := r.Rerank(ctx, "关闭后的调用", passages)
	require.NoError(t, err)
	require.Nil(t, result)
}

func TestRerankCloseCancelsScheduledRestart(t *testing.T) {
	var starts atomic.Int32
	r, err := newSubprocessReranker(func() *exec.Cmd {
		starts.Add(1)
		return rerankChildCommand("crash")
	}, 10*time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, err = r.Rerank(ctx, "退出", []RerankPassage{{Text: "正文"}})
	require.ErrorContains(t, err, "子进程已退出")

	require.NoError(t, r.Close())
	require.EqualValues(t, 1, starts.Load())
}

func TestRerankConcurrentResponsesStayPaired(t *testing.T) {
	r, err := newSubprocessReranker(func() *exec.Cmd { return rerankChildCommand("healthy") }, time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	group, ctx := errgroup.WithContext(ctx)
	for id := range 24 {
		group.Go(func() error {
			got, err := r.Rerank(ctx, "并发请求", []RerankPassage{{ID: id, Text: "正文"}})
			if err != nil {
				return err
			}
			if got == nil || len(got.Order) != 1 || got.Order[0] != id {
				t.Errorf("请求 %d 收到其他请求的响应: %+v", id, got)
			}
			return nil
		})
	}
	require.NoError(t, group.Wait())
}

func TestRerankRequestTimeoutDoesNotWaitForBlockedPipe(t *testing.T) {
	r, err := newSubprocessReranker(func() *exec.Cmd { return rerankChildCommand("blocked") }, time.Second)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, r.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	result, err := r.Rerank(ctx, "阻塞的写入", []RerankPassage{{Text: strings.Repeat("a", 1<<20)}})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, result)
	require.NoError(t, r.Close())
}

func TestRerankWatchdogStopsUnresponsiveProcess(t *testing.T) {
	process, err := startRerankProcess(rerankChildCommand("blocked"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = process.cmd.Process.Kill() })
	exited := make(chan error, 1)
	go func() {
		exited <- process.cmd.Wait()
		close(process.done)
	}()
	req := &rerankWrite{ctx: t.Context(), body: []byte("{}\n"), finished: make(chan struct{})}
	writerDone := make(chan bool, 1)
	stop := make(chan struct{})
	defer close(stop)
	go func() { writerDone <- process.writeRequest(stop, req, 100*time.Millisecond) }()
	wait := time.NewTimer(3 * time.Second)
	defer wait.Stop()
	select {
	case err := <-exited:
		require.Error(t, err)
	case <-wait.C:
		t.Fatal("推理超时后子进程仍未退出")
	}
	require.False(t, <-writerDone)
}

// rerankInput 模拟可提前接收多条请求的 stdin 管道。
type rerankInput chan string

func (p rerankInput) Write(body []byte) (int, error) {
	p <- string(body)
	return len(body), nil
}

func (p rerankInput) Close() error { return nil }

func TestRerankDoesNotSubmitExpiredQueuedRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		input := make(rerankInput, 3)
		output, child := io.Pipe()
		defer child.Close()
		process := &rerankProcess{
			stdin: input, stdout: output, requests: make(chan *rerankWrite), done: make(chan struct{}),
		}
		r := &SubprocessReranker{process: process, stop: make(chan struct{})}
		defer close(r.stop)
		go process.writeRequests(r.stop)
		go func() { _ = process.readStdout() }()

		run := func(ctx context.Context, query string) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := r.Rerank(ctx, query, []RerankPassage{{Text: "正文"}})
				done <- err
			}()
			return done
		}
		firstCtx, cancelFirst := context.WithCancel(t.Context())
		defer cancelFirst()
		first := run(firstCtx, "当前推理")
		var firstRequest rerankRequest
		require.NoError(t, json.Unmarshal([]byte(<-input), &firstRequest))
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, <-run(ctx, "已超时的排队请求"), context.DeadlineExceeded)
		require.Len(t, input, 0, "已失效的排队请求不应写入子进程")

		// 已提交的调用即使取消，也要等子进程实际完成才释放推理位置。
		cancelFirst()
		require.ErrorIs(t, <-first, context.Canceled)
		next := run(t.Context(), "有效请求")
		synctest.Wait()
		require.Len(t, input, 0)
		reply := json.NewEncoder(child)
		require.NoError(t, reply.Encode(rerankResponse{ReqID: firstRequest.ReqID, Order: []int{0}, Scores: []float64{0.75}}))
		var nextRequest rerankRequest
		require.NoError(t, json.Unmarshal([]byte(<-input), &nextRequest))
		require.Equal(t, "有效请求", nextRequest.Query)
		require.NoError(t, reply.Encode(rerankResponse{ReqID: nextRequest.ReqID, Order: []int{0}, Scores: []float64{0.75}}))
		require.NoError(t, <-next)
	})
}
