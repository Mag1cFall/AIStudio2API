package app

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

func TestCheckProxyBatch(t *testing.T) {
	pool := []api.AdminProxy{{Proxy: "http://unreachable.invalid:1234", Available: true, Accounts: 3}, {Proxy: "socks5://example.invalid:1080"}}
	check := func(_ context.Context, address string) error {
		if address == pool[0].Proxy {
			return errors.New("connection failed: " + address)
		}
		return nil
	}
	got, err := checkProxyBatch(t.Context(), pool, []int{1, 0}, check)
	if err != nil || len(got) != 2 || got[0].Index != 1 || !got[0].Available || got[1].Index != 0 || got[1].Available || got[1].CheckedAt.IsZero() {
		t.Fatalf("unexpected check result %v: %v", got, err)
	}
	data, err := json.Marshal(got)
	if err != nil || strings.Contains(string(data), ".invalid") || !pool[0].Available || pool[0].Accounts != 3 {
		t.Fatal("diagnostics must omit addresses and preserve live pool state")
	}
	for _, indices := range [][]int{{-1}, {2}, {0, 0}} {
		if _, err := checkProxyBatch(t.Context(), pool, indices, check); err == nil {
			t.Fatalf("accepted invalid selection %v", indices)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := checkProxyBatch(ctx, pool, []int{0}, check); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation: %v", err)
	}
}
