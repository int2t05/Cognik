// Package turbo 验证唤醒提示与定时扫描的配合。
package turbo

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"cognik/internal/shared/pkg/textutil"

	"github.com/stretchr/testify/require"
)

func TestPrivateHintKeeps172RangeBoundaries(t *testing.T) {
	require.False(t, textutil.HasPrivateHint("http://172.15.1.2/docs"))
	require.True(t, textutil.HasPrivateHint("http://172.16.1.2/docs"))
	require.True(t, textutil.HasPrivateHint("http://172.31.1.2/docs"))
	require.False(t, textutil.HasPrivateHint("http://172.32.1.2/docs"))
}

// 旧队列可能包含当前规则禁止外发的内容。未配置模型时也必须直接跳过。
func TestDiscoveryRechecksPrivateGapBeforeModel(t *testing.T) {
	d := &Discovery{}
	for _, query := range []string{
		"访问 http://[::1]:8080", "连接 fd00:1234::5", "节点 fe80::3%eth0",
		"http://169.254.1.1:8080", "地址 [::ffff:ac10:102]",
		"API Key：fixture_123456", `{"access_token":"fixture-123456"}`,
		"数据库密码=fixture123", "https://user:pass@host/",
	} {
		p, err := d.propose(t.Context(), query)
		require.NoError(t, err)
		require.NotNil(t, p.Eligible)
		require.False(t, *p.Eligible)
		require.Empty(t, p.Question)
	}
	for _, query := range []string{"如何配置 API Key？", "密码应该如何重置？", "IPv6 2001:db8::42 的表示方法", "https://example.org/docs"} {
		require.False(t, textutil.HasPrivateHint(query), query)
	}
}

func TestWorkerWakesImmediatelyAndStillPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wake := make(workerWake, 1)
		started := make(chan time.Time, 3)
		go runPeriodic(ctx, "测试扫描", wake, func(context.Context) error {
			started <- time.Now()
			return nil
		})
		initial := <-started
		wake.notify()
		require.Equal(t, initial, <-started, "本地事件应立即触发扫描")
		require.Equal(t, 10*time.Second, (<-started).Sub(initial), "没有本地事件时仍按间隔扫描")
	})
}
