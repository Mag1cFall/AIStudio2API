package app

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/egress"
)

func TestEgressNavGateGroupsByResolvedIPAndSkipsRequestContext(t *testing.T) {
	orig := lookupEgress
	t.Cleanup(func() { lookupEgress = orig })

	ips := map[string]string{
		"http://127.0.0.1:1001": "203.0.113.10",
		"http://127.0.0.1:1002": "203.0.113.10",
		"http://127.0.0.1:1003": "203.0.113.10",
		"http://127.0.0.1:2001": "198.51.100.1",
		"http://127.0.0.1:2002": "198.51.100.2",
		"http://127.0.0.1:2003": "198.51.100.3",
	}
	lookupEgress = func(_ context.Context, proxy string) (egress.Exit, error) {
		return egress.Exit{IP: ips[proxy]}, nil
	}

	var gate egressNavGate
	runBatch := func(proxies []string) int32 {
		var cur, peak atomic.Int32
		var wg sync.WaitGroup
		for _, proxy := range proxies {
			wg.Add(1)
			go func(p string) {
				defer wg.Done()
				ctx := camoufoxnative.WithPrewarmNavigateGate(context.Background(), func(navCtx context.Context) (func(), error) {
					return gate.acquire(navCtx, p, true)
				})
				release, err := camoufoxnative.AcquirePrewarmNavigate(ctx)
				if err != nil {
					t.Errorf("acquire %s: %v", p, err)
					return
				}
				n := cur.Add(1)
				for {
					prev := peak.Load()
					if n <= prev || peak.CompareAndSwap(prev, n) {
						break
					}
				}
				time.Sleep(40 * time.Millisecond)
				cur.Add(-1)
				release()
			}(proxy)
		}
		wg.Wait()
		return peak.Load()
	}

	// 三个不同代理端口解析为同一出口 IP 时必须串行
	if got := runBatch([]string{"http://127.0.0.1:1001", "http://127.0.0.1:1002", "http://127.0.0.1:1003"}); got != 1 {
		t.Fatalf("same exit IP max concurrency = %d, want 1", got)
	}
	// 三个代理端口解析为不同出口 IP 时应并行
	if got := runBatch([]string{"http://127.0.0.1:2001", "http://127.0.0.1:2002", "http://127.0.0.1:2003"}); got < 2 {
		t.Fatalf("distinct exit IPs max concurrency = %d, want >= 2", got)
	}
	// 预热持锁期间，不带闸门的请求路径上下文不能被阻塞
	holdRelease, err := gate.acquire(context.Background(), "http://127.0.0.1:1001", true)
	if err != nil {
		t.Fatalf("hold acquire: %v", err)
	}
	defer holdRelease()
	reqRelease, err := camoufoxnative.AcquirePrewarmNavigate(context.Background())
	if err != nil || reqRelease != nil {
		t.Fatalf("request context unexpectedly gated: release=%v err=%v", reqRelease != nil, err)
	}
}

func TestEgressNavGateSharesFailedLookupWithoutRepeatedWait(t *testing.T) {
	origLookup := lookupEgress
	origFailTTL := egressNavIPFailTTL
	egressNavIPFailTTL = 120 * time.Millisecond
	t.Cleanup(func() {
		lookupEgress = origLookup
		egressNavIPFailTTL = origFailTTL
	})

	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	lookupEgress = func(_ context.Context, _ string) (egress.Exit, error) {
		calls.Add(1)
		time.Sleep(60 * time.Millisecond)
		if fail.Load() {
			return egress.Exit{}, errors.New("proxy unreachable")
		}
		return egress.Exit{IP: "198.51.100.99"}, nil
	}

	var gate egressNavGate
	const waiters = 4
	start := time.Now()
	var wg sync.WaitGroup
	for range waiters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := gate.resolveIP(context.Background(), "http://127.0.0.1:1999"); got != "" {
				t.Errorf("failed lookup returned %q, want empty", got)
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent failed lookup calls = %d, want 1", got)
	}
	if elapsed >= 180*time.Millisecond {
		t.Fatalf("concurrent waiters waited %v (expected single lookup ~60ms)", elapsed)
	}

	// 短时效内后续调用直接命中失败缓存，不再触发查询
	if got := gate.resolveIP(context.Background(), "http://127.0.0.1:1999"); got != "" {
		t.Fatalf("cached failure returned %q, want empty", got)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("within fail TTL lookup calls = %d, want 1", got)
	}

	// 短时效过期且代理恢复后重新查询并拿到出口 IP
	fail.Store(false)
	time.Sleep(150 * time.Millisecond)
	if got := gate.resolveIP(context.Background(), "http://127.0.0.1:1999"); got != "198.51.100.99" {
		t.Fatalf("after fail TTL resolved IP = %q, want 198.51.100.99", got)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("after recovery lookup calls = %d, want 2", got)
	}
}
