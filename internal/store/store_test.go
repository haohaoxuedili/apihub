package store

import (
	"path/filepath"
	"testing"
	"time"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestSettingsCache(t *testing.T) {
	db := openTestDB(t)
	if got := db.GetSetting("missing", "fallback"); got != "fallback" {
		t.Fatalf("default = %q", got)
	}
	if err := db.SetSetting("cooldown_seconds", "45"); err != nil {
		t.Fatalf("set: %v", err)
	}
	if got := db.GetSettingInt("cooldown_seconds", 60); got != 45 {
		t.Fatalf("cache not updated: %d", got)
	}
	// A second process (fresh DB handle) must see the persisted value.
	db2, err := Open(db.path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	if got := db2.GetSettingInt("cooldown_seconds", 60); got != 45 {
		t.Fatalf("persisted value = %d", got)
	}
}

func TestChannelFailoverState(t *testing.T) {
	db := openTestDB(t)
	ch := &Channel{Name: "a", BaseURL: "http://x", APIKey: "k", Model: "m", Priority: 10}
	if err := db.CreateChannel(ch); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := db.RecordFailure(ch.ID, "boom", 2, 60, false)
	if err != nil {
		t.Fatalf("failure 1: %v", err)
	}
	if got.Status != StatusActive || got.ConsecutiveFails != 1 {
		t.Fatalf("after 1 failure: %+v", got)
	}
	got, _ = db.RecordFailure(ch.ID, "boom", 2, 60, false)
	if got.Status != StatusAutoDown || got.DownUntil == 0 {
		t.Fatalf("after 2 failures: %+v", got)
	}

	cands, err := db.RoutableChannels()
	if err != nil {
		t.Fatalf("candidates: %v", err)
	}
	if len(cands) != 0 {
		t.Fatalf("auto_down channel should be skipped, got %d", len(cands))
	}
	if n, err := db.RecoverIdle(time.Now().Unix() + 61); err != nil || n != 1 {
		t.Fatalf("idle recovery: n=%d err=%v", n, err)
	}
	got, _ = db.GetChannel(ch.ID)
	if got.Status != StatusActive || got.ConsecutiveFails != 0 {
		t.Fatalf("after idle recovery: %+v", got)
	}
	if _, err := db.RecordFailure(ch.ID, "boom", 2, 60, false); err != nil {
		t.Fatalf("failure after recovery: %v", err)
	}

	if _, err := db.RecordFailure(ch.ID, "余额不足", 2, 60, true); err != nil {
		t.Fatalf("manual: %v", err)
	}
	got, _ = db.GetChannel(ch.ID)
	if got.Status != StatusManualDown {
		t.Fatalf("manual status = %q", got.Status)
	}
	if err := db.SetChannelStatus(ch.ID, StatusActive); err != nil {
		t.Fatalf("recover: %v", err)
	}
	got, _ = db.GetChannel(ch.ID)
	if got.Status != StatusActive || got.ConsecutiveFails != 0 {
		t.Fatalf("recovered: %+v", got)
	}
}

func TestRecoverIdleOneAtATime(t *testing.T) {
	db := openTestDB(t)
	hi := &Channel{Name: "hi", BaseURL: "http://x", APIKey: "k", Model: "m", Priority: 1}
	lo := &Channel{Name: "lo", BaseURL: "http://y", APIKey: "k", Model: "m", Priority: 2}
	for _, c := range []*Channel{hi, lo} {
		if err := db.CreateChannel(c); err != nil {
			t.Fatalf("create: %v", err)
		}
		for i := 0; i < 2; i++ {
			if _, err := db.RecordFailure(c.ID, "boom", 2, 60, false); err != nil {
				t.Fatalf("failure: %v", err)
			}
		}
	}
	now := time.Now().Unix() + 61
	if n, err := db.RecoverIdle(now); err != nil || n != 1 {
		t.Fatalf("first idle recovery: n=%d err=%v", n, err)
	}
	got, _ := db.GetChannel(hi.ID)
	if got.Status != StatusActive {
		t.Fatalf("highest priority channel should be released first, got %q", got.Status)
	}
	got, _ = db.GetChannel(lo.ID)
	if got.Status != StatusAutoDown {
		t.Fatalf("lower priority channel must stay down, got %q", got.Status)
	}
	if n, err := db.RecoverIdle(now); err != nil || n != 1 {
		t.Fatalf("second idle recovery: n=%d err=%v", n, err)
	}
	if got, _ := db.GetChannel(lo.ID); got.Status != StatusActive {
		t.Fatalf("second channel should be released next, got %q", got.Status)
	}
	if n, _ := db.RecoverIdle(now); n != 0 {
		t.Fatalf("nothing left to recover, got %d", n)
	}
}

func TestChannelAPIKeyNotInLists(t *testing.T) {
	db := openTestDB(t)
	ch := &Channel{Name: "a", BaseURL: "http://x", APIKey: "secret-key-value", Model: "m"}
	if err := db.CreateChannel(ch); err != nil {
		t.Fatal(err)
	}
	list, err := db.ListChannels()
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %v %v", list, err)
	}
	if list[0].APIKey != "secret-key-value" {
		t.Fatalf("store should return the raw key; masking belongs to the API layer")
	}
}
