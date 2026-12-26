package requestdb

import (
	"bytes"
	"encoding/csv"
	"path/filepath"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

func TestRecordSearchAndExport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.db")
	log := func(level, message string, attrs ...any) {
		if level != "INFO" {
			t.Errorf("%s %s %v", level, message, attrs)
		}
	}
	store, err := Open(path, log)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	for i, row := range []Row{
		{ID: "a", Account: "qa_one@example.invalid", Model: "gemini-4-neon", ModelGroup: "chat", Status: 200},
		{ID: "b", Account: "qaXone@example.invalid", Model: "gemini-4-neon", Status: 429, Error: "limit 80%"},
		{ID: "c", Account: "qa_one@example.invalid", Model: "flash", Status: 200},
		{ID: "d", Account: "qa_one@example.invalid", Model: "gemini-4-neon", Status: 200},
	} {
		row.Time = now.Add(-time.Duration(i+1) * time.Minute)
		store.Record(row)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path, log)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	q := api.UsageRecordQuery{From: now.Add(-time.Hour), To: now, Limit: 20}
	check := func(want string) {
		t.Helper()
		page, err := store.Records(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		for _, row := range page.Items {
			got += row.ID
		}
		if got != want {
			t.Fatalf("%q returned %q, want %q", q.Search, got, want)
		}
	}
	for term, want := range map[string]string{"QA_ONE@": "acd", "NeOn": "abd", "chat": "a", "80%": "b", "_": "acd", "%": "b", "missing": ""} {
		q.Search = term
		check(want)
	}
	q.Filters = api.UsageFilters{"account": {"qa_one@example.invalid"}, "model": {"gemini-4-neon"}}
	q.Status, q.Search, q.Limit = 200, "neo", 1
	check("a")
	q.Before = &api.UsageCursor{Time: now.Add(-time.Minute), ID: "a"}
	check("d")
	var buf bytes.Buffer
	if err := store.ExportRecords(t.Context(), q, &buf); err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(&buf).ReadAll()
	if err != nil || len(rows) != 3 || rows[1][1] != "a" || rows[2][1] != "d" {
		t.Fatalf("export rows=%d, err=%v", len(rows), err)
	}
}
