package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

type DB struct {
	sql  *sql.DB
	path string

	settingsOnce sync.Once
	setMu        sync.RWMutex
	settings     map[string]string

	touchMu   sync.Mutex
	touchSeen map[int64]int64
}

func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	if err := db.Ping(); err != nil {
		return nil, err
	}
	return &DB{sql: db, path: path}, nil
}

func (d *DB) Close() error { return d.sql.Close() }

func (d *DB) Ping() error { return d.sql.Ping() }

const schema = `
CREATE TABLE IF NOT EXISTS settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS channels (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  name              TEXT    NOT NULL,
  base_url          TEXT    NOT NULL,
  api_key           TEXT    NOT NULL,
  model             TEXT    NOT NULL,
  upstream_model    TEXT    NOT NULL DEFAULT '',
  priority          INTEGER NOT NULL DEFAULT 100,
  weight            INTEGER NOT NULL DEFAULT 1,
  status            TEXT    NOT NULL DEFAULT 'active',
  consecutive_fails INTEGER NOT NULL DEFAULT 0,
  down_until        INTEGER NOT NULL DEFAULT 0,
  last_error        TEXT    NOT NULL DEFAULT '',
  last_error_at     INTEGER NOT NULL DEFAULT 0,
  note              TEXT    NOT NULL DEFAULT '',
  created_at        INTEGER NOT NULL,
  updated_at        INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_channels_model ON channels(model);
CREATE INDEX IF NOT EXISTS idx_channels_priority ON channels(model, priority);

CREATE TABLE IF NOT EXISTS api_keys (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  name         TEXT    NOT NULL,
  key          TEXT    NOT NULL UNIQUE,
  enabled      INTEGER NOT NULL DEFAULT 1,
  created_at   INTEGER NOT NULL,
  last_used_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS admin_tokens (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  name         TEXT    NOT NULL,
  token        TEXT    NOT NULL UNIQUE,
  enabled      INTEGER NOT NULL DEFAULT 1,
  created_at   INTEGER NOT NULL,
  last_used_at INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS logs (
  id                 INTEGER PRIMARY KEY AUTOINCREMENT,
  ts                 INTEGER NOT NULL,
  request_id         TEXT    NOT NULL,
  attempt            INTEGER NOT NULL DEFAULT 1,
  final              INTEGER NOT NULL DEFAULT 0,
  channel_id         INTEGER NOT NULL DEFAULT 0,
  channel_name       TEXT    NOT NULL DEFAULT '',
  channel_model      TEXT    NOT NULL DEFAULT '',
  req_model          TEXT    NOT NULL DEFAULT '',
  path               TEXT    NOT NULL DEFAULT '',
  stream             INTEGER NOT NULL DEFAULT 0,
  ok                 INTEGER NOT NULL DEFAULT 0,
  status_code        INTEGER NOT NULL DEFAULT 0,
  err                TEXT    NOT NULL DEFAULT '',
  prompt_tokens      INTEGER NOT NULL DEFAULT 0,
  completion_tokens  INTEGER NOT NULL DEFAULT 0,
  total_tokens       INTEGER NOT NULL DEFAULT 0,
  usage_estimated    INTEGER NOT NULL DEFAULT 0,
  latency_ms         INTEGER NOT NULL DEFAULT 0,
  first_byte_ms      INTEGER NOT NULL DEFAULT 0,
  client_ip          TEXT    NOT NULL DEFAULT '',
  api_key_name       TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_logs_ts ON logs(ts DESC);
CREATE INDEX IF NOT EXISTS idx_logs_channel_ts ON logs(channel_id, ts DESC);
CREATE INDEX IF NOT EXISTS idx_logs_request ON logs(request_id);
CREATE INDEX IF NOT EXISTS idx_logs_final_ts ON logs(final, ts DESC);
CREATE INDEX IF NOT EXISTS idx_logs_model_ts ON logs(req_model, ts DESC);
CREATE INDEX IF NOT EXISTS idx_logs_key_ts ON logs(api_key_name, ts DESC);
`

func (d *DB) Migrate() error {
	if _, err := d.sql.Exec(schema); err != nil {
		return err
	}
	return nil
}

// ---------- settings ----------

func (d *DB) GetSetting(key, def string) string {
	d.settingsOnce.Do(d.loadSettings)
	d.setMu.RLock()
	v, ok := d.settings[key]
	d.setMu.RUnlock()
	if !ok {
		return def
	}
	return v
}

// loadSettings caches the settings table; the process is the only writer, so
// SetSetting keeps the cache in sync and every request avoids extra queries.
func (d *DB) loadSettings() {
	m := map[string]string{}
	rows, err := d.sql.Query(`SELECT key, value FROM settings`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var k, v string
			if rows.Scan(&k, &v) == nil {
				m[k] = v
			}
		}
	}
	d.setMu.Lock()
	d.settings = m
	d.setMu.Unlock()
}

func (d *DB) GetSettingInt(key string, def int) int {
	v := d.GetSetting(key, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return n
}

func (d *DB) SetSetting(key, value string) error {
	if _, err := d.sql.Exec(`INSERT INTO settings(key, value) VALUES(?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value); err != nil {
		return err
	}
	d.settingsOnce.Do(d.loadSettings)
	d.setMu.Lock()
	if d.settings == nil {
		d.settings = map[string]string{}
	}
	d.settings[key] = value
	d.setMu.Unlock()
	return nil
}

// ---------- channels ----------

const channelCols = `id, name, base_url, api_key, model, upstream_model, priority, weight, status,
	consecutive_fails, down_until, last_error, last_error_at, note, created_at, updated_at`

type Channel struct {
	ID               int64  `json:"id"`
	Name             string `json:"name"`
	BaseURL          string `json:"base_url"`
	APIKey           string `json:"api_key"`
	Model            string `json:"model"`
	UpstreamModel    string `json:"upstream_model"`
	Priority         int    `json:"priority"`
	Weight           int    `json:"weight"`
	Status           string `json:"status"`
	ConsecutiveFails int    `json:"consecutive_fails"`
	DownUntil        int64  `json:"down_until"`
	LastError        string `json:"last_error"`
	LastErrorAt      int64  `json:"last_error_at"`
	Note             string `json:"note"`
	CreatedAt        int64  `json:"created_at"`
	UpdatedAt        int64  `json:"updated_at"`

	// runtime stats
	Attempts    int64 `json:"attempts"`
	Successes   int64 `json:"successes"`
	TotalTokens int64 `json:"total_tokens"`
	AvgLatency  int64 `json:"avg_latency_ms"`
}

const (
	StatusActive     = "active"
	StatusAutoDown   = "auto_down"
	StatusManualDown = "manual_down"
)

func (c *Channel) EffectiveModel() string {
	if c.UpstreamModel != "" {
		return c.UpstreamModel
	}
	return c.Model
}

func scanChannel(s interface{ Scan(...any) error }) (*Channel, error) {
	var c Channel
	err := s.Scan(&c.ID, &c.Name, &c.BaseURL, &c.APIKey, &c.Model, &c.UpstreamModel,
		&c.Priority, &c.Weight, &c.Status, &c.ConsecutiveFails, &c.DownUntil,
		&c.LastError, &c.LastErrorAt, &c.Note, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (d *DB) CreateChannel(c *Channel) error {
	now := time.Now().Unix()
	if c.Priority <= 0 {
		// New providers go to the end of the call order by default.
		var max int
		_ = d.sql.QueryRow(`SELECT COALESCE(MAX(priority), 0) FROM channels`).Scan(&max)
		c.Priority = max + 1
	}
	if c.Weight <= 0 {
		c.Weight = 1
	}
	c.CreatedAt, c.UpdatedAt = now, now
	res, err := d.sql.Exec(`INSERT INTO channels
		(name, base_url, api_key, model, upstream_model, priority, weight, status, note, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		c.Name, c.BaseURL, c.APIKey, c.Model, c.UpstreamModel, c.Priority, c.Weight, StatusActive, c.Note, now, now)
	if err != nil {
		return err
	}
	c.ID, _ = res.LastInsertId()
	c.Status = StatusActive
	return nil
}

func (d *DB) UpdateChannel(c *Channel) error {
	_, err := d.sql.Exec(`UPDATE channels SET name=?, base_url=?, api_key=?, model=?, upstream_model=?,
		priority=?, weight=?, note=?, updated_at=? WHERE id=?`,
		c.Name, c.BaseURL, c.APIKey, c.Model, c.UpstreamModel, c.Priority, c.Weight, c.Note, time.Now().Unix(), c.ID)
	return err
}

// ApplyChannelOrder persists a staged UI change: delete some channels and set
// the remaining call order in one transaction. In-flight requests keep using
// the channel snapshot they already loaded.
func (d *DB) ApplyChannelOrder(order, deleted []int64) error {
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	for _, id := range deleted {
		if _, err := tx.Exec(`DELETE FROM channels WHERE id=?`, id); err != nil {
			return err
		}
	}
	for i, id := range order {
		if _, err := tx.Exec(`UPDATE channels SET priority=?, updated_at=? WHERE id=?`, i+1, now, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// LiveMetrics returns requests and tokens in the trailing window.
func (d *DB) LiveMetrics(seconds int64) (int64, int64, error) {
	var reqs, tokens int64
	err := d.sql.QueryRow(`SELECT COUNT(*), COALESCE(SUM(total_tokens), 0) FROM logs
		WHERE final = 1 AND ts >= ?`, time.Now().Unix()-seconds).Scan(&reqs, &tokens)
	return reqs, tokens, err
}

func (d *DB) DeleteChannel(id int64) error {
	res, err := d.sql.Exec(`DELETE FROM channels WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (d *DB) GetChannel(id int64) (*Channel, error) {
	c, err := scanChannel(d.sql.QueryRow(`SELECT `+channelCols+` FROM channels WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

// ListChannels returns channels with lifetime stats attached.
func (d *DB) ListChannels() ([]*Channel, error) {
	rows, err := d.sql.Query(`SELECT ` + channelCols + ` FROM channels ORDER BY priority ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Channel
	for rows.Next() {
		c, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	stats, err := d.AllChannelStats(0)
	if err != nil {
		return nil, err
	}
	for _, c := range out {
		if s, ok := stats[c.ID]; ok {
			c.Attempts, c.Successes, c.TotalTokens, c.AvgLatency = s.Attempts, s.Successes, s.Tokens, s.AvgLatency
		}
	}
	return out, nil
}

// RoutableChannels returns active channels in call order.
func (d *DB) RoutableChannels() ([]*Channel, error) {
	rows, err := d.sql.Query(`SELECT `+channelCols+` FROM channels
		WHERE status = ? ORDER BY priority ASC, weight DESC, id ASC`, StatusActive)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Channel
	for rows.Next() {
		c, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// orderedChannels returns every channel in display order, without stats.
func (d *DB) orderedChannels() ([]*Channel, error) {
	rows, err := d.sql.Query(`SELECT ` + channelCols + ` FROM channels
		ORDER BY priority ASC, weight DESC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Channel
	for rows.Next() {
		c, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MoveChannel swaps a channel with its neighbour and renumbers priorities 1..n,
// so the arrow buttons always produce a stable, gap-free order.
func (d *DB) MoveChannel(id int64, dir int) error {
	list, err := d.orderedChannels()
	if err != nil {
		return err
	}
	idx := -1
	for i, c := range list {
		if c.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return ErrNotFound
	}
	j := idx + dir
	if j < 0 || j >= len(list) {
		return nil
	}
	list[idx], list[j] = list[j], list[idx]
	tx, err := d.sql.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().Unix()
	for i, c := range list {
		if _, err := tx.Exec(`UPDATE channels SET priority=?, updated_at=? WHERE id=?`, i+1, now, c.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d *DB) ChannelModels() ([]string, error) {
	rows, err := d.sql.Query(`SELECT DISTINCT model FROM channels ORDER BY model`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AvailableModels lists models that at least one usable channel can serve.
func (d *DB) AvailableModels() ([]string, error) {
	now := time.Now().Unix()
	rows, err := d.sql.Query(`SELECT DISTINCT model FROM channels
		WHERE status = ? OR (status = ? AND down_until <= ?) ORDER BY model`,
		StatusActive, StatusAutoDown, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// RecordSuccess resets the failure streak of a channel.
func (d *DB) RecordSuccess(id int64) error {
	_, err := d.sql.Exec(`UPDATE channels SET consecutive_fails = 0,
		status = CASE WHEN status = ? THEN ? ELSE status END,
		down_until = CASE WHEN status = ? THEN 0 ELSE down_until END
		WHERE id = ?`, StatusAutoDown, StatusActive, StatusAutoDown, id)
	return err
}

// RecordFailure increments the streak and reports the resulting channel state.
// manual=true parks the channel until an admin re-enables it.
func (d *DB) RecordFailure(id int64, errMsg string, threshold, cooldownSec int, manual bool) (*Channel, error) {
	now := time.Now().Unix()
	msg := strings.TrimSpace(errMsg)
	if len(msg) > 500 {
		msg = msg[:500]
	}
	if _, err := d.sql.Exec(`UPDATE channels SET consecutive_fails = consecutive_fails + 1,
		last_error = ?, last_error_at = ?, updated_at = ? WHERE id = ?`, msg, now, now, id); err != nil {
		return nil, err
	}
	c, err := d.GetChannel(id)
	if err != nil {
		return nil, err
	}
	if manual {
		if _, err := d.sql.Exec(`UPDATE channels SET status = ?, down_until = 0, updated_at = ? WHERE id = ?`,
			StatusManualDown, now, id); err != nil {
			return nil, err
		}
	} else if c.ConsecutiveFails >= threshold {
		if _, err := d.sql.Exec(`UPDATE channels SET status = ?, down_until = ?, updated_at = ? WHERE id = ?`,
			StatusAutoDown, now+int64(cooldownSec), now, id); err != nil {
			return nil, err
		}
	}
	return d.GetChannel(id)
}

func (d *DB) SetChannelStatus(id int64, status string) error {
	if status == StatusActive {
		_, err := d.sql.Exec(`UPDATE channels SET status=?, down_until=0, consecutive_fails=0, updated_at=? WHERE id=?`,
			status, time.Now().Unix(), id)
		return err
	}
	_, err := d.sql.Exec(`UPDATE channels SET status=?, down_until=0, updated_at=? WHERE id=?`,
		status, time.Now().Unix(), id)
	return err
}

// RecoverIdle releases auto_down channels once the gateway has been idle long
// enough and gives them a clean failure streak. At most one channel comes back
// per idle window: the highest-priority one, so the next request doubles as its
// probe. A still-broken channel is demoted again before the next one is tried,
// which keeps the "silence → probe → demote" loop in priority order instead of
// bringing every channel back at once.
func (d *DB) RecoverIdle(now int64) (int64, error) {
	res, err := d.sql.Exec(`UPDATE channels SET status=?, consecutive_fails=0, down_until=0, updated_at=?
		WHERE id = (
			SELECT id FROM channels WHERE status=? AND down_until <= ?
			ORDER BY priority ASC, weight DESC, id ASC LIMIT 1
		)`,
		StatusActive, now, StatusAutoDown, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ---------- api keys ----------

type APIKey struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Key        string `json:"key"`
	Enabled    bool   `json:"enabled"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt int64  `json:"last_used_at"`
}

func (d *DB) ListAPIKeys() ([]*APIKey, error) {
	rows, err := d.sql.Query(`SELECT id, name, key, enabled, created_at, last_used_at FROM api_keys ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*APIKey
	for rows.Next() {
		var k APIKey
		var enabled int
		if err := rows.Scan(&k.ID, &k.Name, &k.Key, &enabled, &k.CreatedAt, &k.LastUsedAt); err != nil {
			return nil, err
		}
		k.Enabled = enabled == 1
		out = append(out, &k)
	}
	return out, rows.Err()
}

func (d *DB) CreateAPIKey(name, key string) (*APIKey, error) {
	now := time.Now().Unix()
	res, err := d.sql.Exec(`INSERT INTO api_keys(name, key, enabled, created_at) VALUES(?,?,1,?)`, name, key, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &APIKey{ID: id, Name: name, Key: key, Enabled: true, CreatedAt: now}, nil
}

func (d *DB) DeleteAPIKey(id int64) error {
	_, err := d.sql.Exec(`DELETE FROM api_keys WHERE id=?`, id)
	return err
}

func (d *DB) SetAPIKeyEnabled(id int64, enabled bool) error {
	v := 0
	if enabled {
		v = 1
	}
	_, err := d.sql.Exec(`UPDATE api_keys SET enabled=? WHERE id=?`, v, id)
	return err
}

func (d *DB) FindAPIKey(key string) (*APIKey, error) {
	var k APIKey
	var enabled int
	err := d.sql.QueryRow(`SELECT id, name, key, enabled, created_at, last_used_at FROM api_keys WHERE key=?`, key).
		Scan(&k.ID, &k.Name, &k.Key, &enabled, &k.CreatedAt, &k.LastUsedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	k.Enabled = enabled == 1
	if !k.Enabled {
		return nil, ErrNotFound
	}
	return &k, nil
}

func (d *DB) TouchAPIKey(id int64) {
	now := time.Now().Unix()
	d.touchMu.Lock()
	if d.touchSeen == nil {
		d.touchSeen = map[int64]int64{}
	}
	if last, ok := d.touchSeen[id]; ok && now-last < 60 {
		d.touchMu.Unlock()
		return
	}
	d.touchSeen[id] = now
	d.touchMu.Unlock()
	_, _ = d.sql.Exec(`UPDATE api_keys SET last_used_at=? WHERE id=?`, now, id)
}

// ---------- admin tokens (management API credentials) ----------

type AdminToken struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Token      string `json:"token"`
	Enabled    bool   `json:"enabled"`
	CreatedAt  int64  `json:"created_at"`
	LastUsedAt int64  `json:"last_used_at"`
}

func (d *DB) ListAdminTokens() ([]*AdminToken, error) {
	rows, err := d.sql.Query(`SELECT id, name, token, enabled, created_at, last_used_at FROM admin_tokens ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*AdminToken
	for rows.Next() {
		var t AdminToken
		var enabled int
		if err := rows.Scan(&t.ID, &t.Name, &t.Token, &enabled, &t.CreatedAt, &t.LastUsedAt); err != nil {
			return nil, err
		}
		t.Enabled = enabled == 1
		out = append(out, &t)
	}
	return out, rows.Err()
}

func (d *DB) CreateAdminToken(name, token string) (*AdminToken, error) {
	now := time.Now().Unix()
	res, err := d.sql.Exec(`INSERT INTO admin_tokens(name, token, enabled, created_at) VALUES(?,?,1,?)`, name, token, now)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return &AdminToken{ID: id, Name: name, Token: token, Enabled: true, CreatedAt: now}, nil
}

func (d *DB) DeleteAdminToken(id int64) error {
	_, err := d.sql.Exec(`DELETE FROM admin_tokens WHERE id=?`, id)
	return err
}

func (d *DB) SetAdminTokenEnabled(id int64, enabled bool) error {
	v := 0
	if enabled {
		v = 1
	}
	_, err := d.sql.Exec(`UPDATE admin_tokens SET enabled=? WHERE id=?`, v, id)
	return err
}

// FindAdminToken resolves an enabled token, used to authenticate management
// API calls that carry no browser session cookie.
func (d *DB) FindAdminToken(token string) (*AdminToken, error) {
	var t AdminToken
	var enabled int
	err := d.sql.QueryRow(`SELECT id, name, token, enabled, created_at, last_used_at FROM admin_tokens WHERE token=?`, token).
		Scan(&t.ID, &t.Name, &t.Token, &enabled, &t.CreatedAt, &t.LastUsedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	t.Enabled = enabled == 1
	if !t.Enabled {
		return nil, ErrNotFound
	}
	return &t, nil
}

func (d *DB) TouchAdminToken(id int64) {
	now := time.Now().Unix()
	d.touchMu.Lock()
	if d.touchSeen == nil {
		d.touchSeen = map[int64]int64{}
	}
	key := -id // admin token ids live in the same dedupe map, offset negative to avoid collision with api key ids
	if last, ok := d.touchSeen[key]; ok && now-last < 60 {
		d.touchMu.Unlock()
		return
	}
	d.touchSeen[key] = now
	d.touchMu.Unlock()
	_, _ = d.sql.Exec(`UPDATE admin_tokens SET last_used_at=? WHERE id=?`, now, id)
}

// ---------- logs ----------

type LogEntry struct {
	ID               int64  `json:"id"`
	TS               int64  `json:"ts"`
	RequestID        string `json:"request_id"`
	Attempt          int    `json:"attempt"`
	Final            bool   `json:"final"`
	ChannelID        int64  `json:"channel_id"`
	ChannelName      string `json:"channel_name"`
	ChannelModel     string `json:"channel_model"`
	ReqModel         string `json:"req_model"`
	Path             string `json:"path"`
	Stream           bool   `json:"stream"`
	OK               bool   `json:"ok"`
	StatusCode       int    `json:"status_code"`
	Err              string `json:"err"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	TotalTokens      int64  `json:"total_tokens"`
	UsageEstimated   bool   `json:"usage_estimated"`
	LatencyMS        int64  `json:"latency_ms"`
	FirstByteMS      int64  `json:"first_byte_ms"`
	ClientIP         string `json:"client_ip"`
	APIKeyName       string `json:"api_key_name"`
	// 1 when this attempt switched to another channel
	Failover bool `json:"failover"`
}

func (d *DB) InsertLog(l *LogEntry) error {
	res, err := d.sql.Exec(`INSERT INTO logs(ts, request_id, attempt, final, channel_id, channel_name, channel_model,
		req_model, path, stream, ok, status_code, err, prompt_tokens, completion_tokens, total_tokens,
		usage_estimated, latency_ms, first_byte_ms, client_ip, api_key_name)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		l.TS, l.RequestID, l.Attempt, b2i(l.Final), l.ChannelID, l.ChannelName, l.ChannelModel,
		l.ReqModel, l.Path, b2i(l.Stream), b2i(l.OK), l.StatusCode, l.Err,
		l.PromptTokens, l.CompletionTokens, l.TotalTokens, b2i(l.UsageEstimated),
		l.LatencyMS, l.FirstByteMS, l.ClientIP, l.APIKeyName)
	if err != nil {
		return err
	}
	l.ID, _ = res.LastInsertId()
	return nil
}

// MarkNotFinal clears the final flag after a later attempt succeeds (the last
// attempt of a request is normally the final one, so this is rarely needed).
func (d *DB) MarkNotFinal(ids []int64) error {
	for _, id := range ids {
		if _, err := d.sql.Exec(`UPDATE logs SET final=0 WHERE id=?`, id); err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) SetLogFinal(id int64, final bool) error {
	_, err := d.sql.Exec(`UPDATE logs SET final=? WHERE id=?`, b2i(final), id)
	return err
}

// UpdateLogFailure rewrites a log row that was already inserted as a success,
// used when a stream dies after the response was committed.
func (d *DB) UpdateLogFailure(id int64, status int, errMsg string) error {
	if len(errMsg) > 1000 {
		errMsg = errMsg[:1000]
	}
	_, err := d.sql.Exec(`UPDATE logs SET ok=0, status_code=?, err=? WHERE id=?`, status, errMsg, id)
	return err
}

// UpdateLogUsage fills token usage and first-byte timing after the upstream
// body has been consumed: streaming logs are inserted before usage arrives.
func (d *DB) UpdateLogUsage(id, prompt, completion, total, firstByte int64) error {
	_, err := d.sql.Exec(`UPDATE logs SET prompt_tokens=?, completion_tokens=?, total_tokens=?, first_byte_ms=?
		WHERE id=?`, prompt, completion, total, firstByte, id)
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (d *DB) PurgeLogs(before int64) (int64, error) {
	res, err := d.sql.Exec(`DELETE FROM logs WHERE ts < ?`, before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ---------- stats ----------

type LogFilter struct {
	ChannelID int64
	From      int64
	To        int64
	Status    string // "", "ok", "fail"
	Model     string
	KeyName   string
	FinalOnly bool
	Path      string
	RequestID string
	Page      int
	PageSize  int
}

func (f LogFilter) where() (string, []any) {
	var conds []string
	var args []any
	if f.ChannelID > 0 {
		conds = append(conds, "channel_id = ?")
		args = append(args, f.ChannelID)
	}
	if f.From > 0 {
		conds = append(conds, "ts >= ?")
		args = append(args, f.From)
	}
	if f.To > 0 {
		conds = append(conds, "ts <= ?")
		args = append(args, f.To)
	}
	switch f.Status {
	case "ok":
		conds = append(conds, "ok = 1")
	case "fail":
		conds = append(conds, "ok = 0")
	}
	if f.Model != "" {
		conds = append(conds, "req_model = ?")
		args = append(args, f.Model)
	}
	if f.KeyName != "" {
		conds = append(conds, "api_key_name = ?")
		args = append(args, f.KeyName)
	}
	if f.FinalOnly {
		conds = append(conds, "final = 1")
	}
	if f.Path != "" {
		conds = append(conds, "path = ?")
		args = append(args, f.Path)
	}
	if f.RequestID != "" {
		conds = append(conds, "request_id = ?")
		args = append(args, f.RequestID)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func (d *DB) QueryLogs(f LogFilter) ([]*LogEntry, int64, error) {
	if f.Page < 1 {
		f.Page = 1
	}
	if f.PageSize <= 0 || f.PageSize > 500 {
		f.PageSize = 50
	}
	where, args := f.where()
	var total int64
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM logs`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	q := `SELECT id, ts, request_id, attempt, final, channel_id, channel_name, channel_model, req_model,
		path, stream, ok, status_code, err, prompt_tokens, completion_tokens, total_tokens,
		usage_estimated, latency_ms, first_byte_ms, client_ip, api_key_name
		FROM logs` + where + ` ORDER BY id DESC LIMIT ? OFFSET ?`
	args = append(args, f.PageSize, (f.Page-1)*f.PageSize)
	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []*LogEntry
	for rows.Next() {
		var l LogEntry
		var final, stream, ok, est int
		if err := rows.Scan(&l.ID, &l.TS, &l.RequestID, &l.Attempt, &final, &l.ChannelID, &l.ChannelName,
			&l.ChannelModel, &l.ReqModel, &l.Path, &stream, &ok, &l.StatusCode, &l.Err,
			&l.PromptTokens, &l.CompletionTokens, &l.TotalTokens, &est, &l.LatencyMS,
			&l.FirstByteMS, &l.ClientIP, &l.APIKeyName); err != nil {
			return nil, 0, err
		}
		l.Final, l.Stream, l.OK, l.UsageEstimated = final == 1, stream == 1, ok == 1, est == 1
		l.Failover = !l.Final
		out = append(out, &l)
	}
	return out, total, rows.Err()
}

func (d *DB) ExportLogs(f LogFilter) ([]*LogEntry, error) {
	f.Page, f.PageSize = 1, 20000
	out, _, err := d.QueryLogs(f)
	return out, err
}

type Totals struct {
	Requests    int64 `json:"requests"`
	Success     int64 `json:"success"`
	Failed      int64 `json:"failed"`
	Failovers   int64 `json:"failovers"`
	Prompt      int64 `json:"prompt_tokens"`
	Completion  int64 `json:"completion_tokens"`
	Tokens      int64 `json:"total_tokens"`
	AvgLatency  int64 `json:"avg_latency_ms"`
	ActiveChans int64 `json:"active_channels"`
	DownChans   int64 `json:"down_channels"`
}

func (d *DB) TotalsBetween(from, to int64) (*Totals, error) {
	t := &Totals{}
	q := `SELECT COUNT(*), COALESCE(SUM(ok),0), COALESCE(SUM(prompt_tokens),0),
		COALESCE(SUM(completion_tokens),0), COALESCE(SUM(total_tokens),0), COALESCE(CAST(AVG(latency_ms) AS INTEGER),0)
		FROM logs WHERE final = 1 AND ts >= ? AND ts <= ?`
	if err := d.sql.QueryRow(q, from, to).Scan(&t.Requests, &t.Success, &t.Prompt, &t.Completion, &t.Tokens, &t.AvgLatency); err != nil {
		return nil, err
	}
	t.Failed = t.Requests - t.Success
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM logs WHERE final = 0 AND ts >= ? AND ts <= ?`, from, to).Scan(&t.Failovers); err != nil {
		return nil, err
	}
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM channels WHERE status = ?`, StatusActive).Scan(&t.ActiveChans); err != nil {
		return nil, err
	}
	if err := d.sql.QueryRow(`SELECT COUNT(*) FROM channels WHERE status != ?`, StatusActive).Scan(&t.DownChans); err != nil {
		return nil, err
	}
	return t, nil
}

type Bucket struct {
	TS       int64 `json:"ts"`
	Requests int64 `json:"requests"`
	Success  int64 `json:"success"`
	Tokens   int64 `json:"tokens"`
}

func (d *DB) Series(from, to, step int64) ([]*Bucket, error) {
	return d.seriesWithChannel(0, from, to, step)
}

func (d *DB) SeriesForChannel(channelID, from, to, step int64) ([]*Bucket, error) {
	return d.seriesWithChannel(channelID, from, to, step)
}

func (d *DB) seriesWithChannel(channelID, from, to, step int64) ([]*Bucket, error) {
	step = max(step, 60)
	q := `SELECT (ts / ?) * ? AS bucket, COUNT(*), COALESCE(SUM(ok),0), COALESCE(SUM(total_tokens),0)
		FROM logs WHERE final = 1 AND ts >= ? AND ts <= ?`
	args := []any{step, step, from, to}
	if channelID > 0 {
		q += ` AND channel_id = ?`
		args = append(args, channelID)
	}
	q += ` GROUP BY bucket ORDER BY bucket`
	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Bucket
	for rows.Next() {
		var b Bucket
		if err := rows.Scan(&b.TS, &b.Requests, &b.Success, &b.Tokens); err != nil {
			return nil, err
		}
		out = append(out, &b)
	}
	return out, rows.Err()
}

type ChannelStat struct {
	ChannelID  int64 `json:"channel_id"`
	Attempts   int64 `json:"attempts"`
	Successes  int64 `json:"successes"`
	Tokens     int64 `json:"total_tokens"`
	AvgLatency int64 `json:"avg_latency_ms"`
}

func (d *DB) AllChannelStats(from int64) (map[int64]*ChannelStat, error) {
	q := `SELECT channel_id, COUNT(*), COALESCE(SUM(ok),0), COALESCE(SUM(total_tokens),0), COALESCE(CAST(AVG(latency_ms) AS INTEGER),0)
		FROM logs WHERE channel_id > 0`
	var args []any
	if from > 0 {
		q += ` AND ts >= ?`
		args = append(args, from)
	}
	q += ` GROUP BY channel_id`
	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]*ChannelStat{}
	for rows.Next() {
		var s ChannelStat
		if err := rows.Scan(&s.ChannelID, &s.Attempts, &s.Successes, &s.Tokens, &s.AvgLatency); err != nil {
			return nil, err
		}
		out[s.ChannelID] = &s
	}
	return out, rows.Err()
}

func (d *DB) ChannelStat(id, from int64) (*ChannelStat, error) {
	m, err := d.AllChannelStats(from)
	if err != nil {
		return nil, err
	}
	if s, ok := m[id]; ok {
		return s, nil
	}
	return &ChannelStat{ChannelID: id}, nil
}

func (d *DB) TopErrors(from int64, limit int) ([]map[string]any, error) {
	rows, err := d.sql.Query(`SELECT status_code, err, COUNT(*) c FROM logs
		WHERE ok = 0 AND ts >= ? GROUP BY status_code, err ORDER BY c DESC LIMIT ?`, from, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var code int
		var msg string
		var c int64
		if err := rows.Scan(&code, &msg, &c); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{"status_code": code, "error": msg, "count": c})
	}
	return out, rows.Err()
}

func (d *DB) LastLogAt() int64 {
	var ts sql.NullInt64
	_ = d.sql.QueryRow(`SELECT MAX(ts) FROM logs`).Scan(&ts)
	return ts.Int64
}

func (d *DB) CountChannels() (int64, error) {
	var n int64
	err := d.sql.QueryRow(`SELECT COUNT(*) FROM channels`).Scan(&n)
	return n, err
}

func (d *DB) String() string { return fmt.Sprintf("store(%p)", d) }
