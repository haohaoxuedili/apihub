package server

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"apihub/internal/mail"
	"apihub/internal/store"
)

type rangeSpec struct {
	Label string `json:"label"`
	From  int64  `json:"from"`
	To    int64  `json:"to"`
	Step  int64  `json:"step"`
}

func stepFor(seconds int64) int64 {
	switch {
	case seconds <= 3600:
		return 60
	case seconds <= 6*3600:
		return 300
	case seconds <= 24*3600:
		return 1800
	case seconds <= 7*86400:
		return 3600
	default:
		return 86400
	}
}

func parseRange(v string) rangeSpec {
	now := time.Now().Unix()
	to := now + 60
	spec := rangeSpec{Label: "24h", From: now - 24*3600, To: to, Step: 1800}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1h":
		spec = rangeSpec{"1h", now - 3600, to, 60}
	case "6h":
		spec = rangeSpec{"6h", now - 6*3600, to, 300}
	case "7d":
		spec = rangeSpec{"7d", now - 7*86400, to, 3600}
	case "30d":
		spec = rangeSpec{"30d", now - 30*86400, to, 21600}
	case "24h", "":
		spec = rangeSpec{"24h", now - 86400, to, 1800}
	}
	return spec
}

func (s *Server) apiOverview(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	spec := parseRange(q.Get("range"))
	if from := atoi64(q.Get("from")); from > 0 {
		to := atoi64(q.Get("to"))
		if to <= 0 {
			to = time.Now().Unix() + 60
		}
		if to > from {
			spec = rangeSpec{Label: "custom", From: from, To: to, Step: stepFor(to - from)}
		}
	}
	totals, err := s.db.TotalsBetween(spec.From, spec.To)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	series, _ := s.db.Series(spec.From, spec.To, spec.Step)
	channels, _ := s.db.ListChannels()
	// Channel numbers follow the selected range, not lifetime.
	if stats, err := s.db.AllChannelStats(spec.From); err == nil {
		for _, c := range channels {
			if st, ok := stats[c.ID]; ok {
				c.Attempts, c.Successes, c.TotalTokens, c.AvgLatency = st.Attempts, st.Successes, st.Tokens, st.AvgLatency
			} else {
				c.Attempts, c.Successes, c.TotalTokens, c.AvgLatency = 0, 0, 0, 0
			}
		}
	}
	errorsTop, _ := s.db.TopErrors(spec.From, 6)
	logs, _, _ := s.db.QueryLogs(store.LogFilter{From: spec.From, To: spec.To, FinalOnly: true, Page: 1, PageSize: 12})
	for _, c := range channels {
		c.APIKey = maskSecret(c.APIKey)
	}

	liveReqs, liveTokens, _ := s.db.LiveMetrics(60)
	writeJSON(w, http.StatusOK, map[string]any{
		"range":             spec,
		"totals":            totals,
		"series":            emptySeries(spec, series),
		"channels":          channels,
		"errors":            errorsTop,
		"recent":            logs,
		"mode":              s.db.GetSetting("mode", "auto"),
		"public_model":      s.db.GetSetting("public_model", ""),
		"manual_channel_id": s.db.GetSettingInt("manual_channel_id", 0),
		"concurrency":       s.inflight.Load(),
		"live":              map[string]int64{"rpm": liveReqs, "tpm": liveTokens},
	})
}

// emptySeries fills gaps so the chart draws a continuous line.
func emptySeries(spec rangeSpec, got []*store.Bucket) []*store.Bucket {
	first := (spec.From / spec.Step) * spec.Step
	byTS := map[int64]*store.Bucket{}
	for _, b := range got {
		byTS[b.TS] = b
	}
	out := make([]*store.Bucket, 0, (spec.To-spec.From)/spec.Step+2)
	for ts := first; ts <= spec.To; ts += spec.Step {
		if b, ok := byTS[ts]; ok {
			out = append(out, b)
		} else {
			out = append(out, &store.Bucket{TS: ts})
		}
	}
	return out
}

func (s *Server) apiChannels(w http.ResponseWriter, r *http.Request) {
	list, err := s.db.ListChannels()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	for _, c := range list {
		c.APIKey = maskSecret(c.APIKey)
	}
	writeJSON(w, http.StatusOK, map[string]any{"channels": list})
}

// maskSecret keeps list responses free of usable upstream keys; the detail
// endpoint returns the real value for the reveal button.
func maskSecret(s string) string {
	if len(s) <= 10 {
		return "••••••••"
	}
	return s[:6] + "…" + s[len(s)-4:]
}

type channelPayload struct {
	Name          string `json:"name"`
	BaseURL       string `json:"base_url"`
	APIKey        string `json:"api_key"`
	Model         string `json:"model"`
	UpstreamModel string `json:"upstream_model"`
	Priority      int    `json:"priority"`
	Weight        int    `json:"weight"`
	Note          string `json:"note"`
}

func (p *channelPayload) normalize() error {
	p.Name = strings.TrimSpace(p.Name)
	p.BaseURL = strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	p.APIKey = strings.TrimSpace(p.APIKey)
	p.Model = strings.TrimSpace(p.Model)
	p.UpstreamModel = strings.TrimSpace(p.UpstreamModel)
	p.Note = strings.TrimSpace(p.Note)
	if p.Name == "" {
		p.Name = defaultChannelName(p.BaseURL, p.Model)
	}
	if !strings.HasPrefix(p.BaseURL, "http://") && !strings.HasPrefix(p.BaseURL, "https://") {
		return fmt.Errorf("Base URL 必须以 http:// 或 https:// 开头")
	}
	if p.APIKey == "" {
		return fmt.Errorf("API Key 不能为空")
	}
	// One gateway-wide model id is exposed to clients; each channel only needs
	// the provider's own model name.
	effective := p.UpstreamModel
	if effective == "" {
		effective = p.Model
	}
	if effective == "" {
		return fmt.Errorf("上游模型 ID 不能为空")
	}
	p.Model, p.UpstreamModel = effective, effective
	if p.Priority < 0 {
		p.Priority = 0
	}
	if p.Weight < 0 {
		p.Weight = 0
	}
	return nil
}

// defaultChannelName keeps the add form to three fields: the name comes from
// the provider host (or the model id when the URL is unusual).
func defaultChannelName(baseURL, model string) string {
	if u, err := url.Parse(strings.TrimSpace(baseURL)); err == nil && u.Host != "" {
		return strings.TrimPrefix(u.Host, "www.")
	}
	if model != "" {
		return model
	}
	return "provider"
}

func (s *Server) apiChannelCreate(w http.ResponseWriter, r *http.Request) {
	var p channelPayload
	if err := decodeJSON(w, r, &p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	if err := p.normalize(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	c := &store.Channel{
		Name: p.Name, BaseURL: p.BaseURL, APIKey: p.APIKey, Model: p.Model,
		UpstreamModel: p.UpstreamModel, Priority: p.Priority, Weight: p.Weight, Note: p.Note,
	}
	if err := s.db.CreateChannel(c); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channel": c})
}

func (s *Server) apiChannelUpdate(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	old, err := s.db.GetChannel(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "渠道不存在"})
		return
	}
	var p channelPayload
	if err := decodeJSON(w, r, &p); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	if p.APIKey == "" {
		p.APIKey = old.APIKey
	}
	if p.Name == "" {
		p.Name = old.Name
	}
	if p.Priority <= 0 {
		p.Priority = old.Priority
	}
	if p.Weight <= 0 {
		p.Weight = old.Weight
	}
	if err := p.normalize(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	old.Name, old.BaseURL, old.APIKey, old.Model = p.Name, p.BaseURL, p.APIKey, p.Model
	old.UpstreamModel, old.Priority, old.Weight, old.Note = p.UpstreamModel, p.Priority, p.Weight, p.Note
	if err := s.db.UpdateChannel(old); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiChannelDelete(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.db.DeleteChannel(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiChannelRecover(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if _, err := s.db.GetChannel(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "渠道不存在"})
		return
	}
	if err := s.db.SetChannelStatus(id, store.StatusActive); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiChannelDisable(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if _, err := s.db.GetChannel(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "渠道不存在"})
		return
	}
	if err := s.db.SetChannelStatus(id, store.StatusManualDown); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiChannelsApply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Order   []int64 `json:"order"`
		Deleted []int64 `json:"deleted"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	if len(req.Order) == 0 && len(req.Deleted) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "没有需要保存的更改"})
		return
	}
	if err := s.db.ApplyChannelOrder(req.Order, req.Deleted); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	manual := int64(s.db.GetSettingInt("manual_channel_id", 0))
	for _, id := range req.Deleted {
		if id == manual {
			_ = s.db.SetSetting("manual_channel_id", "0")
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiChannelMove(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var req struct {
		Direction string `json:"direction"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	dir := 0
	switch req.Direction {
	case "up":
		dir = -1
	case "down":
		dir = 1
	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "direction 只能是 up 或 down"})
		return
	}
	if err := s.db.MoveChannel(id, dir); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiChannelDetail(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	c, err := s.db.GetChannel(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "渠道不存在"})
		return
	}
	spec := parseRange(r.URL.Query().Get("range"))
	stat, _ := s.db.ChannelStat(id, spec.From)
	series, _ := s.db.SeriesForChannel(id, spec.From, spec.To, spec.Step)
	logs, total, _ := s.db.QueryLogs(store.LogFilter{ChannelID: id, Page: 1, PageSize: 20})
	writeJSON(w, http.StatusOK, map[string]any{
		"channel": c,
		"range":   spec,
		"stat":    stat,
		"series":  emptySeries(spec, series),
		"logs":    logs,
		"total":   total,
	})
}

func (s *Server) apiChannelTest(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	c, err := s.db.GetChannel(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "渠道不存在"})
		return
	}
	model := c.UpstreamModel
	if model == "" {
		model = c.Model
	}
	payload, _ := json.Marshal(map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": "hi"}},
		"max_tokens": 1,
		"stream":     false,
	})
	start := time.Now()
	url := joinURL(c.BaseURL, "/v1/chat/completions")
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("User-Agent", "apihub/1.0")
	client := &http.Client{Timeout: 25 * time.Second, Transport: s.client.Transport}
	resp, err := client.Do(req)
	lat := time.Since(start).Milliseconds()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "latency_ms": lat, "error": trimErr(err)})
		return
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var env struct {
		Error json.RawMessage `json:"error"`
		Usage struct {
			TotalTokens int `json:"total_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(body, &env)
	if resp.StatusCode/100 != 2 || len(env.Error) > 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "status": resp.StatusCode, "latency_ms": lat, "error": extractError(body),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "status": resp.StatusCode, "latency_ms": lat,
		"tokens": env.Usage.TotalTokens, "model": model,
	})
}

func (s *Server) apiLogs(w http.ResponseWriter, r *http.Request) {
	f := logFilterFromQuery(r)
	if f.Page < 1 {
		f.Page = 1
	}
	if f.PageSize <= 0 {
		f.PageSize = 50
	}
	logs, total, err := s.db.QueryLogs(f)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"logs": logs, "total": total, "page": f.Page, "page_size": f.PageSize,
	})
}

func logFilterFromQuery(r *http.Request) store.LogFilter {
	q := r.URL.Query()
	f := store.LogFilter{
		ChannelID: atoi64(q.Get("channel_id")),
		From:      atoi64(q.Get("from")),
		To:        atoi64(q.Get("to")),
		Status:    q.Get("status"),
		Model:     q.Get("model"),
		KeyName:   q.Get("key"),
		FinalOnly: q.Get("final") == "1",
		Page:      int(atoi64(q.Get("page"))),
		PageSize:  int(atoi64(q.Get("page_size"))),
		RequestID: q.Get("request_id"),
	}
	if rng := q.Get("range"); rng != "" && f.From == 0 {
		spec := parseRange(rng)
		f.From, f.To = spec.From, spec.To
	}
	return f
}

func (s *Server) apiLogsCSV(w http.ResponseWriter, r *http.Request) {
	f := logFilterFromQuery(r)
	logs, err := s.db.ExportLogs(f)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=logs-%s.csv", time.Now().Format("20060102-150405")))
	_, _ = w.Write([]byte{0xEF, 0xBB, 0xBF})
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"时间", "请求ID", "渠道", "请求模型", "上游模型", "接口", "流式", "结果", "状态码",
		"输入Token", "输出Token", "总Token", "耗时ms", "首字ms", "重试中", "密钥", "IP", "错误"})
	for _, l := range logs {
		result := "成功"
		if !l.OK {
			result = "失败"
		}
		_ = cw.Write([]string{
			time.Unix(l.TS, 0).Format("2006-01-02 15:04:05"), csvCell(l.RequestID), csvCell(l.ChannelName),
			csvCell(l.ReqModel), csvCell(l.ChannelModel), csvCell(l.Path), boolStr(l.Stream), result,
			strconv.Itoa(l.StatusCode), strconv.FormatInt(l.PromptTokens, 10),
			strconv.FormatInt(l.CompletionTokens, 10), strconv.FormatInt(l.TotalTokens, 10),
			strconv.FormatInt(l.LatencyMS, 10), strconv.FormatInt(l.FirstByteMS, 10), boolStr(!l.Final),
			csvCell(l.APIKeyName), csvCell(l.ClientIP), csvCell(l.Err),
		})
	}
	cw.Flush()
}

func boolStr(b bool) string {
	if b {
		return "是"
	}
	return "否"
}

// csvCell neutralises spreadsheet formula injection in exported values.
func csvCell(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '	', '\r':
		return "'" + s
	}
	return s
}

func (s *Server) apiMeta(w http.ResponseWriter, r *http.Request) {
	models, _ := s.db.ChannelModels()
	channels, _ := s.db.ListChannels()
	keys, _ := s.db.ListAPIKeys()
	type chRef struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	refs := make([]chRef, 0, len(channels))
	for _, c := range channels {
		refs = append(refs, chRef{ID: c.ID, Name: c.Name})
	}
	keyNames := make([]string, 0, len(keys))
	for _, k := range keys {
		keyNames = append(keyNames, k.Name)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"models":       models,
		"channels":     refs,
		"keys":         keyNames,
		"site_name":    s.db.GetSetting("site_name", "API 聚合台"),
		"public_model": s.db.GetSetting("public_model", ""),
	})
}

func (s *Server) apiGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"site_name":               s.db.GetSetting("site_name", "API 聚合台"),
		"public_model":            s.db.GetSetting("public_model", ""),
		"mode":                    s.db.GetSetting("mode", "auto"),
		"manual_channel_id":       s.db.GetSettingInt("manual_channel_id", 0),
		"fail_threshold":          s.db.GetSettingInt("fail_threshold", 2),
		"recover_idle_seconds":    s.db.GetSettingInt("recover_idle_seconds", 900),
		"max_attempts":            s.db.GetSettingInt("max_attempts", 5),
		"request_timeout_seconds": s.db.GetSettingInt("request_timeout_seconds", 300),
		"stream_timeout_seconds":  s.db.GetSettingInt("stream_timeout_seconds", 600),
		"log_retention_days":      s.db.GetSettingInt("log_retention_days", 30),
		"alert_enabled":           s.db.GetSetting("alert_enabled", "1") == "1",
		"alert_cooldown_seconds":  s.db.GetSettingInt("alert_cooldown_seconds", 3600),
		"smtp_host":               s.db.GetSetting("smtp_host", ""),
		"smtp_port":               s.db.GetSettingInt("smtp_port", 587),
		"smtp_username":           s.db.GetSetting("smtp_username", ""),
		"smtp_password_set":       s.db.GetSetting("smtp_password", "") != "",
		"smtp_from":               s.db.GetSetting("smtp_from", ""),
		"smtp_to":                 s.db.GetSetting("smtp_to", ""),
		"smtp_tls":                s.db.GetSetting("smtp_tls", "0") == "1",
		"version":                 Version,
	})
}

// settingsPayload uses pointers so a partial update (for example switching the
// mode from the dashboard) never clears unrelated fields.
type settingsPayload struct {
	SiteName           *string `json:"site_name"`
	PublicModel        *string `json:"public_model"`
	Mode               *string `json:"mode"`
	ManualChannelID    *int    `json:"manual_channel_id"`
	FailThreshold      *int    `json:"fail_threshold"`
	RecoverIdleSeconds *int    `json:"recover_idle_seconds"`
	MaxAttempts        *int    `json:"max_attempts"`
	RequestTimeout     *int    `json:"request_timeout_seconds"`
	StreamTimeout      *int    `json:"stream_timeout_seconds"`
	LogRetentionDays   *int    `json:"log_retention_days"`
	AlertEnabled       *bool   `json:"alert_enabled"`
	AlertCooldown      *int    `json:"alert_cooldown_seconds"`
	SMTPHost           *string `json:"smtp_host"`
	SMTPPort           *int    `json:"smtp_port"`
	SMTPUsername       *string `json:"smtp_username"`
	SMTPPassword       *string `json:"smtp_password"`
	SMTPFrom           *string `json:"smtp_from"`
	SMTPTo             *string `json:"smtp_to"`
	SMTPTLS            *bool   `json:"smtp_tls"`
}

func (s *Server) apiPutSettings(w http.ResponseWriter, r *http.Request) {
	var req settingsPayload
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请求格式错误"})
		return
	}
	set := func(key, value string) { _ = s.db.SetSetting(key, value) }
	clampInt := func(p *int, key string, lo, hi, def int) {
		if p == nil {
			return
		}
		v := *p
		if v <= 0 {
			v = def
		}
		if v < lo {
			v = lo
		}
		if v > hi {
			v = hi
		}
		set(key, strconv.Itoa(v))
	}
	clampBool := func(p *bool, key string) {
		if p == nil {
			return
		}
		if *p {
			set(key, "1")
		} else {
			set(key, "0")
		}
	}

	if req.SiteName != nil {
		name := strings.TrimSpace(*req.SiteName)
		if name == "" {
			name = "API 聚合台"
		}
		set("site_name", name)
	}
	if req.PublicModel != nil {
		set("public_model", strings.TrimSpace(*req.PublicModel))
	}
	if req.Mode != nil {
		m := *req.Mode
		if m != "manual" {
			m = "auto"
		}
		set("mode", m)
	}
	if req.ManualChannelID != nil {
		id := *req.ManualChannelID
		if id < 0 {
			id = 0
		}
		set("manual_channel_id", strconv.Itoa(id))
	}
	clampInt(req.FailThreshold, "fail_threshold", 1, 10, 2)
	clampInt(req.RecoverIdleSeconds, "recover_idle_seconds", 1, 86400, 900)
	clampInt(req.MaxAttempts, "max_attempts", 1, 20, 5)
	clampInt(req.RequestTimeout, "request_timeout_seconds", 10, 3600, 300)
	clampInt(req.StreamTimeout, "stream_timeout_seconds", 10, 7200, 600)
	clampInt(req.LogRetentionDays, "log_retention_days", 1, 3650, 30)
	clampInt(req.AlertCooldown, "alert_cooldown_seconds", 60, 86400, 3600)
	clampBool(req.AlertEnabled, "alert_enabled")
	clampBool(req.SMTPTLS, "smtp_tls")
	if req.SMTPHost != nil {
		set("smtp_host", strings.TrimSpace(*req.SMTPHost))
	}
	if req.SMTPPort != nil {
		clampInt(req.SMTPPort, "smtp_port", 1, 65535, 587)
	}
	if req.SMTPUsername != nil {
		set("smtp_username", strings.TrimSpace(*req.SMTPUsername))
	}
	if req.SMTPPassword != nil && *req.SMTPPassword != "" {
		set("smtp_password", *req.SMTPPassword)
	}
	if req.SMTPFrom != nil {
		set("smtp_from", strings.TrimSpace(*req.SMTPFrom))
	}
	if req.SMTPTo != nil {
		set("smtp_to", strings.TrimSpace(*req.SMTPTo))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiTestMail(w http.ResponseWriter, r *http.Request) {
	cfg := s.smtpConfig()
	if !cfg.Valid() {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请先填写 SMTP 服务器、发件人和收件人"})
		return
	}
	site := s.db.GetSetting("site_name", "API 聚合台")
	body := "这是一封来自 " + site + " 的测试邮件。\n\n收到它说明渠道余额告警可以正常发送。\n"
	if err := mail.Send(cfg, "【"+site+"】SMTP 测试邮件", body); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiKeys(w http.ResponseWriter, r *http.Request) {
	keys, _ := s.db.ListAPIKeys()
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

func (s *Server) apiKeyCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	_ = decodeJSON(w, r, &req)
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "密钥 " + time.Now().Format("01-02 15:04")
	}
	key := "sk-apihub-" + randomHex(24)
	k, err := s.db.CreateAPIKey(name, key)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": k})
}

func (s *Server) apiKeyDelete(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.db.DeleteAPIKey(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiKeyToggle(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	if err := s.db.SetAPIKeyEnabled(id, req.Enabled); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- admin tokens (management API credentials) ----------

func (s *Server) apiAdminTokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := s.db.ListAdminTokens()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
}

func (s *Server) apiAdminTokenCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	_ = decodeJSON(w, r, &req)
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "管理 Token " + time.Now().Format("01-02 15:04")
	}
	token := "sk-admin-" + randomHex(24)
	t, err := s.db.CreateAdminToken(name, token)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": t.ID, "name": t.Name, "token": t.Token, "enabled": t.Enabled, "created_at": t.CreatedAt,
	})
}

func (s *Server) apiAdminTokenDelete(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := s.db.DeleteAdminToken(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) apiAdminTokenToggle(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "bad request"})
		return
	}
	if err := s.db.SetAdminTokenEnabled(id, req.Enabled); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func atoi64(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}
