package aistudio

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

func subscriptionAccount(id string, tier BenefitTier, models ...Model) *Account {
	return &Account{ID: id, Config: DefaultAccountConfig(id), State: AccountReady, BenefitTier: tier, Models: models}
}

func TestSubscriptionAccounts(t *testing.T) {
	for _, tc := range []struct {
		model Model
		want  []string
	}{
		{Model{ID: "gemini-4-neon"}, []string{"pro", "ultra"}},
		{Model{ID: "other-paid", Paid: true}, []string{"pro", "ultra"}},
		{Model{ID: "requires-pro", AccessModes: []int64{1, 3, 4}}, []string{"pro", "ultra"}},
		{Model{ID: "requires-ultra", Paid: true, AccessModes: []int64{1, 4}}, []string{"ultra"}},
		{Model{ID: "public"}, nil},
	} {
		t.Run(tc.model.ID, func(t *testing.T) {
			m := tc.model
			m.Methods = []string{"generateContent"}
			disabled := subscriptionAccount("disabled", BenefitTierPro, m)
			disabled.Config.Enabled = false
			pool := NewAccountPool([]*Account{
				subscriptionAccount("free", BenefitTierFree, m), subscriptionAccount("pro", BenefitTierPro, m),
				subscriptionAccount("ultra", BenefitTierUltra, m), subscriptionAccount("plus", BenefitTierPlus, m), disabled,
				subscriptionAccount("missing", BenefitTierPro),
			}, 1)
			catalog := pool.CatalogModels([]Model{m})[0]
			if !slices.Equal(catalog.AutoAccountIDs, tc.want) || (catalog.AutoAccountIDs == nil) != (tc.want == nil) {
				t.Fatalf("auto list %v, want %v", catalog.AutoAccountIDs, tc.want)
			}
			want := tc.want
			if want == nil {
				want = []string{"free", "pro", "ultra", "plus"}
			}
			selection := AccountSelection{ModelID: m.ID, Method: "generateContent"}
			got, err := pool.ClassifyCandidates(t.Context(), selection, nil)
			slices.Sort(got.StandbyReady)
			slices.Sort(want)
			if err != nil || !slices.Equal(got.StandbyReady, want) {
				t.Fatalf("routed %v, err %v", got, err)
			}
			if pool.PublicModels([]Model{catalog})[0].AutoAccountIDs != nil {
				t.Fatal("public model contains account IDs")
			}
		})
	}
}

func TestSubscriptionMembershipChanges(t *testing.T) {
	m := Model{ID: "gemini-4-neon", Methods: []string{"generateContent"}}
	pool := NewAccountPool([]*Account{subscriptionAccount("free", BenefitTierFree, m)}, 1)
	sel := AccountSelection{ModelID: m.ID, Method: "generateContent"}
	check := func(want ...string) {
		t.Helper()
		catalog := pool.CatalogModels([]Model{m})[0]
		if catalog.AutoAccountIDs == nil || !slices.Equal(catalog.AutoAccountIDs, want) {
			t.Fatalf("auto list %v, want %v", catalog.AutoAccountIDs, want)
		}
		if len(want) == 0 {
			data, err := json.Marshal(catalog)
			var dto map[string]any
			if err != nil || json.Unmarshal(data, &dto) != nil || dto["auto_account_ids"] == nil {
				t.Fatal("missing explicit empty list")
			}
			var denied *ModelAccessError
			if _, err := pool.ClassifyCandidates(t.Context(), sel, nil); !errors.As(err, &denied) || !slices.Contains(denied.AccessModes, 3) {
				t.Fatalf("missing entitlement error: %v", err)
			}
		}
	}
	check()
	if err := pool.Add(subscriptionAccount("new", BenefitTierPro, m)); err != nil {
		t.Fatal(err)
	}
	check("new")
	if err := pool.SetCatalog("free", BenefitTierPro, []Model{m}); err != nil {
		t.Fatal(err)
	}
	check("free", "new")
	pool.SetModelAccounts(map[string][]string{m.ID: {"new"}})
	got, err := pool.ClassifyCandidates(t.Context(), sel, nil)
	if err != nil || !slices.Equal(got.StandbyReady, []string{"new"}) {
		t.Fatalf("manual restriction ignored %v %v", got, err)
	}
	check("free", "new")
	if err := pool.SetCatalog("new", BenefitTierFree, []Model{m}); err != nil {
		t.Fatal(err)
	}
	check("free")
	if got := pool.PeekCandidates(pool.ScopedSelection(t.Context(), sel)); got.Eligible {
		t.Fatal("fell back outside the binding or to Free")
	}
	pool.SetModelAccounts(nil)
	if err := pool.SetCatalog("free", BenefitTierFree, []Model{m}); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestSubscriptionLeaseScopes(t *testing.T) {
	paid := Model{ID: "gemini-4-neon", Methods: []string{"generateContent"}}
	pool := NewAccountPool([]*Account{
		subscriptionAccount("free", BenefitTierFree, paid),
		subscriptionAccount("pro", BenefitTierPro, paid),
	}, 1)
	pool.SetAPIKeyAccounts(map[string][]string{"limited": {"free"}})
	for _, sel := range []AccountSelection{
		{ModelID: paid.ID, Method: "generateContent"},
		{Models: []AccountSelection{{ModelID: paid.ID}}, Method: "generateContent"},
	} {
		lease, _, err := pool.TryAcquireFor(t.Context(), sel)
		if err != nil || lease == nil || lease.Account().ID != "pro" {
			t.Fatalf("expected Pro lease, got %v, err %v", lease, err)
		}
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
		if lease, _, _ := pool.TryAcquireFor(ContextWithAPIKey(t.Context(), "limited"), sel); lease != nil {
			t.Fatal("key limited to Free must not get a paid model lease")
		}
		sel.AccountID = "free"
		if lease, _, _ := pool.TryAcquireFor(t.Context(), sel); lease != nil {
			t.Fatal("explicit account bypassed the paid model requirement")
		}
	}
}

func TestSubscriptionExplicitUltraTakesPriority(t *testing.T) {
	paid := Model{ID: "premium", Paid: true, Methods: []string{"generateContent"}}
	ultra := paid
	ultra.AccessModes = []int64{4}
	pool := NewAccountPool([]*Account{
		subscriptionAccount("ultra", BenefitTierUltra, ultra),
		subscriptionAccount("pro", BenefitTierPro, paid),
	}, 1)
	if got := pool.CatalogModels([]Model{ultra})[0].AutoAccountIDs; !slices.Equal(got, []string{"ultra"}) {
		t.Fatalf("paid flag overrode explicit Ultra requirement: %v", got)
	}
	if err := pool.SetCatalog("pro", BenefitTierPro, []Model{{ID: paid.ID, Methods: paid.Methods, AccessModes: []int64{1}}}); err != nil {
		t.Fatal(err)
	}
	if pool.PeekCandidates(AccountSelection{ModelID: paid.ID, AccountID: "pro"}).Eligible {
		t.Fatal("API-key-only entry must not allow subscription access")
	}
}

func TestSubscriptionAcrossCatalogs(t *testing.T) {
	m := Model{ID: "other", Methods: []string{"generateContent"}, CapabilityOptions: map[string][]string{"aliases": {"other-latest"}}}
	paid := m
	paid.Paid = true
	pool := NewAccountPool([]*Account{subscriptionAccount("free", BenefitTierFree, m), subscriptionAccount("pro", BenefitTierPro, m)}, 1)
	if pool.CatalogModels([]Model{m})[0].AutoAccountIDs != nil {
		t.Fatal("should start unrestricted")
	}
	if err := pool.SetCatalog("pro", BenefitTierPro, []Model{paid}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"other", "models/other-latest"} {
		sel := AccountSelection{ModelID: id, Method: "generateContent"}
		if got := pool.PeekCandidates(sel); !slices.Equal(got.StandbyReady, []string{"pro"}) {
			t.Fatalf("mixed catalogs: %v", got)
		}
		sel.AccountID = "free"
		if got := pool.PeekCandidates(sel); got.Eligible {
			t.Fatal("Free pin bypassed subscription")
		}
	}
	pool.SetBuildChatAccounts([]string{"pro"})
	if got := pool.CatalogModels([]Model{paid})[0].AutoAccountIDs; len(got) != 0 {
		t.Fatalf("Build-only account was included: %v", got)
	}
	pool.SetBuildChatAccounts(nil)
	if err := pool.SetCatalog("pro", BenefitTierPro, []Model{m}); err != nil {
		t.Fatal(err)
	}
	if pool.CatalogModels([]Model{m})[0].AutoAccountIDs != nil {
		t.Fatal("stale subscription restriction")
	}
}
