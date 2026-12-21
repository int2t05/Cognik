package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// 端口不可用时向进程入口返回失败，后台任务尚未执行。
func TestRunFailsBeforeStartingWorkersOnOccupiedPort(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	a := &app{
		server: &http.Server{Addr: listener.Addr().String()},
		workers: []func(context.Context){func(context.Context) {
			t.Error("监听失败时启动了后台任务")
		}},
	}
	require.ErrorContains(t, a.run(t.Context()), "HTTP 服务监听失败")
}

// 使用真实本地监听验证主动关闭和监听异常均会停止后台任务。
func TestServeStopsWorkers(t *testing.T) {
	for _, abortListener := range []bool{false, true} {
		name := "主动关闭"
		if abortListener {
			name = "监听异常"
		}
		t.Run(name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer listener.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			workerDone := make(chan struct{})
			a := &app{
				server: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusNoContent)
				})},
				workers: []func(context.Context){func(ctx context.Context) {
					<-ctx.Done()
					close(workerDone)
				}},
			}
			result := make(chan error, 1)
			go func() { result <- a.serve(ctx, listener) }()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.Addr().String(), nil)
			require.NoError(t, err)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusNoContent, resp.StatusCode)

			if abortListener {
				require.NoError(t, listener.Close())
			} else {
				cancel()
			}
			select {
			case err := <-result:
				if abortListener {
					require.ErrorIs(t, err, net.ErrClosed)
				} else {
					require.NoError(t, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("服务关闭超时")
			}
			select {
			case <-workerDone:
			default:
				t.Fatal("服务退出前应等待后台任务退出")
			}
		})
	}
}
