package requestdb

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/sqlitedb"
)

func TestPlanSamples(t *testing.T) {
	loc, err := time.LoadLocation(pacificQuotaTZ)
	if err != nil {
		t.Fatal(err)
	}
	// 固定在太平洋夏令时切换后的配额日，同步写入以免后台按真实时间清理测试数据。
	now := time.Date(2026, 3, 9, 21, 0, 0, 0, loc)
	db, _, err := sqlitedb.Open(filepath.Join(t.TempDir(), "quota.db"), schema, statementCache)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := &Store{db: db}
	const model = "test-model"
	const plan = "HTTP 429: You've reached your usage limit (resets in 4 hours)"
	var batch []write
	add := func(r Row) {
		r.ID = fmt.Sprint(len(batch))
		batch = append(batch, write{row: &r})
	}
	day := func(id string, age, successes int, message string) {
		at := now.AddDate(0, 0, -age).Add(-time.Hour)
		for range successes {
			add(Row{
				Time: at.Add(-time.Hour), Model: model, Account: id, Status: 200, State: "completed", Channel: "playground",
				UpstreamCalls: []api.UpstreamCall{{Model: model, Account: id, Channel: "playground", State: "completed"}},
			})
		}
		add(Row{
			Time: at, Model: model, Account: id, State: "failed", Status: 429, Error: message,
			Attempts: []api.RequestAttempt{{Model: model, Account: id, Tier: "Pro", Error: message}},
		})
	}
	day("a", 0, 45, plan)
	day("a", 0, 0, plan)
	day("b", 0, 51, plan)
	day("a", 1, 38, plan)
	day("a", 13, 12, plan)
	day("a", 14, 10, plan)
	day("no-success", 0, 0, plan)
	day("short", 0, 5, "HTTP 429: You've reached your usage limit (resets in 2 minutes)")
	day("other", 0, 3, "HTTP 429: Resource exhausted")
	day("daily", 0, 7, "HTTP 429: Quota exceeded for metric requests_per_model_per_user_per_day, limit: 70")
	day("daily", 0, 0, plan)
	day("tokens", 0, 3, "HTTP 429: Quota exceeded for metric tokens_per_model_per_user_per_day")
	day("tokens", 0, 0, plan)
	day("search", 0, 2, plan+" search_grounding_request_per_project_per_day_per_user")
	day("retry", 0, 8, "HTTP 429: short")
	at := now.Add(-time.Hour)
	add(Row{
		Time: at, Model: "fallback", Account: "winner", Status: 200, State: "completed",
		Attempts: []api.RequestAttempt{{Model: model, Account: "retry", Tier: "Ultra", Error: plan}},
	})
	add(Row{Time: at, Path: "/v1beta/models/" + model + ":countTokens", Model: model, Account: "other", Status: 429, State: "failed", Error: plan})
	add(Row{Time: at.Add(-time.Hour), Model: model, Account: "other", Status: 429, State: "failed", Error: plan})
	if err := store.write(batch); err != nil {
		t.Fatal(err)
	}
	// 首次扫描和复用历史配额日缓存应得到相同的结果。
	for range 2 {
		report, err := store.Quotas(t.Context(), now)
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Limits) != 1 || report.Limits[0].Requests != 70 {
			t.Fatalf("observations %+v", report.Limits)
		}
		want := []api.QuotaPlanSample{
			{Account: "a", Model: model, Tier: "Pro", QDay: "2026-02-24", Requests: 12},
			{Account: "a", Model: model, Tier: "Pro", QDay: "2026-03-08", Requests: 38},
			{Account: "a", Model: model, Tier: "Pro", QDay: "2026-03-09", Requests: 45},
			{Account: "b", Model: model, Tier: "Pro", QDay: "2026-03-09", Requests: 51},
			{Account: "retry", Model: model, Tier: "Ultra", QDay: "2026-03-09", Requests: 8},
		}
		if !slices.Equal(report.PlanSamples, want) {
			t.Fatalf("PlanSamples = %+v, want %+v", report.PlanSamples, want)
		}
	}
}
