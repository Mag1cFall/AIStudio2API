package aistudio

import (
	"context"
	"testing"
)

// TestRoutingRoundRobin1000Turns 核对轮询连续 1000 次请求均匀轮转且 fill-first 保持首位账户粘性
func TestRoutingRoundRobin1000Turns(t *testing.T) {
	model := Model{
		ID:           "gemini-4-hydrogen",
		Methods:      []string{"generateContent"},
		Capabilities: map[string]bool{"chat_model": true},
	}
	accounts := []*Account{
		{ID: "a@example.com", Config: AccountConfig{Label: "a", Enabled: true}, State: AccountReady, Models: []Model{model}},
		{ID: "b@example.com", Config: AccountConfig{Label: "b", Enabled: true}, State: AccountReady, Models: []Model{model}},
		{ID: "c@example.com", Config: AccountConfig{Label: "c", Enabled: true}, State: AccountReady, Models: []Model{model}},
	}
	pool := NewAccountPool(accounts, 1)
	pool.SetRoutingStrategy("round-robin")
	sel := AccountSelection{ModelID: model.ID, Method: "generateContent"}

	counts := map[string]int{}
	lastSeen := map[string]int{"a@example.com": -1, "b@example.com": -1, "c@example.com": -1}
	for i := range 1000 {
		lease, err := pool.AcquireFor(context.Background(), sel)
		if err != nil {
			t.Fatalf("turn %d: %v", i, err)
		}
		id := lease.Account().ID
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
		counts[id]++
		if prev := lastSeen[id]; prev >= 0 && i-prev != 3 {
			t.Fatalf("turn %d: account %s gap=%d, want exact 3-way rotation", i, id, i-prev)
		}
		lastSeen[id] = i
	}
	for _, a := range accounts {
		if counts[a.ID] < 333 || counts[a.ID] > 334 {
			t.Fatalf("account %s count=%d, want 333 or 334", a.ID, counts[a.ID])
		}
	}

	pool.SetRoutingStrategy("fill-first")
	for i := range 5 {
		lease, err := pool.AcquireFor(context.Background(), sel)
		if err != nil {
			t.Fatalf("fill-first %d: %v", i, err)
		}
		id := lease.Account().ID
		_ = lease.Release()
		if id != "a@example.com" {
			t.Fatalf("fill-first turn %d picked %s, want a@example.com", i, id)
		}
	}
}
