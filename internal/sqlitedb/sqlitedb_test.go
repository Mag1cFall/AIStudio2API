package sqlitedb

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestOpenAppliesSchema 验证已有库打开后与建表语句一致：补上缺少的列，删除未定义的表与索引，Reclaim 后空闲页交还文件系统
func TestOpenAppliesSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`CREATE TABLE items (id TEXT PRIMARY KEY, name TEXT NOT NULL);
INSERT INTO items VALUES ('a', 'first'), ('b', 'second');
CREATE INDEX items_name_legacy ON items(name);
CREATE TABLE legacy (data BLOB);
INSERT INTO legacy SELECT zeroblob(4096) FROM (WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 256) SELECT i FROM n);`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	schema := `CREATE TABLE IF NOT EXISTS items (id TEXT PRIMARY KEY, name TEXT NOT NULL, size INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS items_size ON items(size);`
	db, _, err := Open(path, schema, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	objects, err := schemaObjects(db)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(objects))
	for name, kind := range objects {
		names = append(names, kind+":"+name)
	}
	slices.Sort(names)
	if strings.Join(names, ",") != "index:items_size,table:items" {
		t.Fatalf("表结构对象 = %v", names)
	}
	var sizes string
	if err := db.QueryRow(`SELECT group_concat(id || '=' || size, ',') FROM (SELECT id, size FROM items ORDER BY id)`).Scan(&sizes); err != nil || sizes != "a=0,b=0" {
		t.Fatalf("补列后的记录 = %q err=%v", sizes, err)
	}
	if err := Reclaim(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	var mode, free int
	if err := db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil || mode != incrementalVacuum {
		t.Fatalf("auto_vacuum = %d err=%v", mode, err)
	}
	if err := db.QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil || free != 0 {
		t.Fatalf("freelist_count = %d err=%v", free, err)
	}
}

// TestOpenRestoresIndexAfterDowngradeAndReupgrade 验证升级后被旧版本把索引改回单列再升级打开时，复合索引列与查询计划能恢复
func TestOpenRestoresIndexAfterDowngradeAndReupgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "downgrade.db")
	newSchema := `CREATE TABLE IF NOT EXISTS requests (id TEXT PRIMARY KEY, time INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS requests_time ON requests(time, id);`
	// 1. 新版本建库（写入复合索引与 user_version）
	db, _, err := Open(path, newSchema, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO requests VALUES ('a', 100), ('b', 200), ('c', 200)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// 2. 模拟旧版本打开新库：按旧结构把 requests_time 改回单列索引，但不改 PRAGMA user_version
	legacy, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`DROP INDEX IF EXISTS requests_time;
CREATE INDEX requests_time ON requests(time);`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	// 3. 再次以新版本打开，断言复合索引 (time, id) 与无 TEMP B-TREE 查询计划均已恢复
	db, _, err = Open(path, newSchema, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT name FROM pragma_index_info('requests_time') ORDER BY seqno`)
	if err != nil {
		t.Fatal(err)
	}
	var cols []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, name)
	}
	_ = rows.Close()
	if strings.Join(cols, ",") != "time,id" {
		t.Fatalf("索引列 = %v, want [time id]", cols)
	}
	planRows, err := db.Query(`EXPLAIN QUERY PLAN SELECT id FROM requests WHERE time >= 0 AND (time, id) < (200, 'c') ORDER BY time DESC, id DESC LIMIT 10`)
	if err != nil {
		t.Fatal(err)
	}
	var details []string
	for planRows.Next() {
		var id, parent, notused int
		var detail string
		if err := planRows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		details = append(details, detail)
	}
	_ = planRows.Close()
	plan := strings.Join(details, " | ")
	if !strings.Contains(plan, "requests_time") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("查询计划未恢复走复合索引: %s", plan)
	}
}
