package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/chainwise/backend/internal/config"
)

// newTestStore 为每个用例创建独立的临时数据库文件。
//
// 使用真实文件而非 :memory:，因为要覆盖 WAL 与 busy_timeout 等 DSN 行为，
// 内存库不会暴露"database is locked"这类真实部署问题。
func newTestStore(t *testing.T) *Store {
	t.Helper()

	dsn := filepath.ToSlash(filepath.Join(t.TempDir(), "audit.db")) +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"

	s, err := New(&config.DatabaseConfig{DSN: dsn, MaxOpenConns: 1})
	if err != nil {
		t.Fatalf("open test store failed: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store failed: %v", err)
		}
	})
	return s
}

func sampleLog(requestID, username, verdict string) *AuditLog {
	return &AuditLog{
		RequestID:      requestID,
		Username:       username,
		Role:           "风控审核员",
		DataLevel:      "L3",
		Scene:          "attack-test",
		PromptHash:     "0xdeadbeef",
		Verdict:        verdict,
		BlockStage:     "",
		RiskType:       "normal",
		TotalLatencyMs: 12,
	}
}

// ==================== 初始化 ====================

func TestNewRejectsInvalidConfig(t *testing.T) {
	if _, err := New(nil); err == nil {
		t.Error("New(nil) should fail")
	}
	if _, err := New(&config.DatabaseConfig{}); err == nil {
		t.Error("New with empty DSN should fail")
	}
}

func TestNewCreatesAuditTable(t *testing.T) {
	s := newTestStore(t)

	if err := s.Ping(); err != nil {
		t.Fatalf("ping failed: %v", err)
	}
	if !s.DB().Migrator().HasTable(&AuditLog{}) {
		t.Error("audit_log table should exist after AutoMigrate")
	}
}

// ==================== 写入幂等 ====================

// TestCreateAuditLogIsIdempotent 同一个 RequestID 重复写入不得产生重复行。
//
// 这是 MQ"至少一次投递"语义下的必要保护：消息重投时不能把审计记录写成两条。
func TestCreateAuditLogIsIdempotent(t *testing.T) {
	s := newTestStore(t)

	first := sampleLog("req-1", "alice", "pass")
	if err := s.CreateAuditLog(first); err != nil {
		t.Fatalf("first insert failed: %v", err)
	}

	// 同一个 RequestID 再写一次，且内容不同：应被静默忽略，不报错也不覆盖。
	duplicate := sampleLog("req-1", "bob", "block")
	if err := s.CreateAuditLog(duplicate); err != nil {
		t.Fatalf("duplicate insert should not fail: %v", err)
	}

	total, err := s.CountAuditLogs(time.Time{}, "")
	if err != nil {
		t.Fatalf("count failed: %v", err)
	}
	if total != 1 {
		t.Errorf("audit rows = %d, want 1 (duplicate must be ignored)", total)
	}

	got, err := s.GetAuditLog("req-1")
	if err != nil || got == nil {
		t.Fatalf("get audit log failed: %v", err)
	}
	if got.Username != "alice" {
		t.Errorf("username = %q, want alice (first write must win)", got.Username)
	}
}

func TestCreateAuditLogValidatesInput(t *testing.T) {
	s := newTestStore(t)

	if err := s.CreateAuditLog(nil); err == nil {
		t.Error("nil entry should fail")
	}
	if err := s.CreateAuditLog(&AuditLog{}); err == nil {
		t.Error("entry without request_id should fail")
	}
}

// TestCreateAuditLogFillsCreatedAt 未显式设置时间时应自动补当前时间。
func TestCreateAuditLogFillsCreatedAt(t *testing.T) {
	s := newTestStore(t)

	entry := sampleLog("req-time", "alice", "pass")
	if err := s.CreateAuditLog(entry); err != nil {
		t.Fatalf("insert failed: %v", err)
	}
	if entry.CreatedAt.IsZero() {
		t.Error("CreatedAt should be filled in")
	}
}

// ==================== 查询 ====================

func TestListAuditLogsPagination(t *testing.T) {
	s := newTestStore(t)

	base := time.Now().Add(-time.Hour)
	for i := 0; i < 5; i++ {
		entry := sampleLog(
			"req-"+string(rune('a'+i)),
			"alice",
			"pass",
		)
		// 让写入时间递增，保证排序可预测
		entry.CreatedAt = base.Add(time.Duration(i) * time.Minute)
		if err := s.CreateAuditLog(entry); err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}

	page1, total, err := s.ListAuditLogs(AuditFilter{}, 0, 2)
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if total != 5 {
		t.Errorf("total = %d, want 5", total)
	}
	if len(page1) != 2 {
		t.Fatalf("page1 size = %d, want 2", len(page1))
	}

	// 默认按时间倒序：第一页第一条应是最新的 req-e
	if page1[0].RequestID != "req-e" {
		t.Errorf("first item = %q, want req-e (newest first)", page1[0].RequestID)
	}

	page2, _, err := s.ListAuditLogs(AuditFilter{}, 2, 2)
	if err != nil {
		t.Fatalf("list page2 failed: %v", err)
	}
	if len(page2) != 2 || page2[0].RequestID != "req-c" {
		t.Errorf("page2 first = %v, want req-c", page2)
	}

	// 两页不得有重复记录
	if page1[0].RequestID == page2[0].RequestID {
		t.Error("pages must not overlap")
	}
}

func TestListAuditLogsFilter(t *testing.T) {
	s := newTestStore(t)

	entries := []*AuditLog{
		sampleLog("req-pass", "alice", "pass"),
		sampleLog("req-block", "alice", "block"),
		sampleLog("req-bob", "bob", "pass"),
	}
	for _, e := range entries {
		if err := s.CreateAuditLog(e); err != nil {
			t.Fatalf("insert failed: %v", err)
		}
	}

	blocked, total, err := s.ListAuditLogs(AuditFilter{Verdict: "block"}, 0, 10)
	if err != nil {
		t.Fatalf("filter by verdict failed: %v", err)
	}
	if total != 1 || len(blocked) != 1 || blocked[0].RequestID != "req-block" {
		t.Errorf("verdict filter returned %d rows (total=%d), want only req-block", len(blocked), total)
	}

	alice, total, err := s.ListAuditLogs(AuditFilter{Username: "alice"}, 0, 10)
	if err != nil {
		t.Fatalf("filter by username failed: %v", err)
	}
	if total != 2 || len(alice) != 2 {
		t.Errorf("username filter returned %d rows (total=%d), want 2", len(alice), total)
	}
}

// TestListAuditLogsClampsLimit limit 越界时应回落到默认值，避免被请求参数拖垮。
func TestListAuditLogsClampsLimit(t *testing.T) {
	s := newTestStore(t)

	for i := 0; i < 3; i++ {
		if err := s.CreateAuditLog(sampleLog("req-clamp-"+string(rune('a'+i)), "alice", "pass")); err != nil {
			t.Fatalf("insert failed: %v", err)
		}
	}

	items, _, err := s.ListAuditLogs(AuditFilter{}, -5, 0)
	if err != nil {
		t.Fatalf("list failed: %v", err)
	}
	if len(items) != 3 {
		t.Errorf("items = %d, want 3 (negative offset clamped, default limit applied)", len(items))
	}
}

func TestGetAuditLogNotFound(t *testing.T) {
	s := newTestStore(t)

	got, err := s.GetAuditLog("req-missing")
	if err != nil {
		t.Fatalf("missing record should not return an error, got: %v", err)
	}
	if got != nil {
		t.Errorf("got %+v, want nil for missing record", got)
	}

	if _, err := s.GetAuditLog(""); err == nil {
		t.Error("empty request_id should fail")
	}
}

// ==================== 统计 ====================

func TestCountAuditLogsAndDistinctUsers(t *testing.T) {
	s := newTestStore(t)

	since := time.Now().Add(-time.Minute)
	old := sampleLog("req-old", "carol", "pass")
	old.CreatedAt = time.Now().Add(-2 * time.Hour)

	fresh := []*AuditLog{
		sampleLog("req-1", "alice", "pass"),
		sampleLog("req-2", "alice", "block"),
		sampleLog("req-3", "bob", "block"),
	}
	for _, e := range append(fresh, old) {
		if err := s.CreateAuditLog(e); err != nil {
			t.Fatalf("insert failed: %v", err)
		}
	}

	// 全部记录
	if n, err := s.CountAuditLogs(time.Time{}, ""); err != nil || n != 4 {
		t.Errorf("total = %d (err=%v), want 4", n, err)
	}

	// since 之后：应排除 2 小时前的 carol
	if n, err := s.CountAuditLogs(since, ""); err != nil || n != 3 {
		t.Errorf("recent total = %d (err=%v), want 3", n, err)
	}

	if n, err := s.CountAuditLogs(since, "block"); err != nil || n != 2 {
		t.Errorf("recent blocked = %d (err=%v), want 2", n, err)
	}

	if n, err := s.CountDistinctUsers(since); err != nil || n != 2 {
		t.Errorf("distinct users = %d (err=%v), want 2", n, err)
	}
}
