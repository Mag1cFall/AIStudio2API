package aistudio

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// TestSettle 页面资源请求在上限内结束时立即返回，一直不结束时到上限返回成功，取消与其他错误原样返回
func TestSettle(t *testing.T) {
	broken := errors.New("已关闭")
	for name, test := range map[string]struct {
		resources, cancel time.Duration
		failure           error
		elapsed           time.Duration
		want              error
	}{
		"正常结束":   {200 * time.Millisecond, time.Hour, nil, 200 * time.Millisecond, nil},
		"一直不结束":  {time.Hour, 2 * time.Hour, nil, settleTimeout, nil},
		"途中取消":   {time.Hour, time.Second, nil, time.Second, context.Canceled},
		"VM 已关闭": {time.Second, time.Hour, broken, time.Second, broken},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				defer time.AfterFunc(test.cancel, cancel).Stop()
				started := time.Now()
				err := settle(ctx, func(ctx context.Context) error {
					select {
					case <-time.After(test.resources):
						return test.failure
					case <-ctx.Done():
						return ctx.Err()
					}
				})
				if elapsed := time.Since(started); !errors.Is(err, test.want) || elapsed != test.elapsed {
					t.Errorf("用时 %v，错误 %v，应为 %v、%v", elapsed, err, test.elapsed, test.want)
				}
			})
		})
	}
}
