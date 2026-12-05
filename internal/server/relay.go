package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"apihub/internal/store"
)

type relayMeta struct {
	prompt, completion, total int64
	firstByte                 int64
	finish                    bool
}

// relayHandler is the OpenAI-compatible entry point. It routes by the "model"
// field, tries channels in priority order and fails over on errors that can
// heal on their own (429, 5xx, connection problems).
func (s *Server) relayHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := randomID()
	w.Header().Set("X-Request-Id", reqID)

	key, err := s.apiKeyFromRequest(r)
	if err != nil {
		openAIError(w, http.StatusUnauthorized, "invalid_api_key", "invalid or missing API key")
		return
	}
	clientIP := clientIPOf(r)

	if r.Method == http.MethodGet && strings.TrimSuffix(r.URL.Path, "/") == "/v1/models" {
		s.serveModels(w)
		return
	}

	s.inflight.Add(1)
	defer s.inflight.Add(-1)

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<20))
	if err != nil {
		openAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
		return
	}

	ct := r.Header.Get("Content-Type")
	if ct != "" && !strings.Contains(ct, "application/json") && len(body) > 0 {
		openAIError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "only JSON bodies are supported by this gateway")
		return
	}

	var peek struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(body, &peek)
	if strings.TrimSpace(peek.Model) == "" {
		openAIError(w, http.StatusBadRequest, "invalid_request_error", "missing required field: model")
		return
	}

	publicModel := s.db.GetSetting("public_model", "")
	if publicModel != "" && peek.Model != publicModel {
		openAIError(w, http.StatusNotFound, "model_not_found", "this gateway serves only: "+publicModel)
		return
	}

	// Track idleness before counting this request, so a long quiet period is
	// what releases auto-demoted channels (not a fixed timer). Switching back
	// mid-traffic would rebuild the prompt cache on the other provider and
	// cost more, so recovery stays tied to a real idle window.
	now := time.Now().Unix()
	prev := s.lastReq.Swap(now)
	manualMode := s.db.GetSetting("mode", "auto") == "manual"
	idleWindow := s.db.GetSettingInt("recover_idle_seconds", 900)
	if !manualMode {
		idle := now
		if prev > 0 {
			idle = now - prev
		}
		if int(idle) >= idleWindow {
			if n, err := s.db.RecoverIdle(now); err == nil && n > 0 {
				s.logf("idle recovery: %d channel(s) back to active", n)
			}
		}
	}

	candidates, err := s.pickChannels(manualMode)
	if err != nil {
		openAIError(w, http.StatusInternalServerError, "server_error", "failed to load channels")
		return
	}
	if len(candidates) == 0 {
		msg := "no available channel for model " + peek.Model
		if manualMode {
			msg = "manual mode: the selected channel is missing or deleted"
		}
		openAIError(w, http.StatusServiceUnavailable, "no_channel", msg)
		return
	}

	threshold := s.db.GetSettingInt("fail_threshold", 2)
	cooldown := idleWindow
	maxAttempts := s.db.GetSettingInt("max_attempts", 5)
	if manualMode || maxAttempts < 1 {
		maxAttempts = 1
	}
	if maxAttempts > len(candidates) {
		maxAttempts = len(candidates)
	}

	var lastLogID int64
	var lastStatus int
	var lastBody []byte
	var lastErrMsg string
	committed := false

	for i := 0; i < maxAttempts; i++ {
		ch := candidates[i]
		attemptStart := time.Now()
		meta := &relayMeta{}
		res, upstreamBody, errText := s.callChannel(r, ch, body, peek.Model, meta, reqID)
		latency := time.Since(attemptStart).Milliseconds()

		entry := &store.LogEntry{
			TS:               time.Now().Unix(),
			RequestID:        reqID,
			Attempt:          i + 1,
			ChannelID:        ch.ID,
			ChannelName:      ch.Name,
			ChannelModel:     ch.EffectiveModel(),
			ReqModel:         peek.Model,
			Path:             r.URL.Path,
			Stream:           peek.Stream,
			StatusCode:       res.status,
			PromptTokens:     meta.prompt,
			CompletionTokens: meta.completion,
			TotalTokens:      meta.total,
			LatencyMS:        latency,
			FirstByteMS:      meta.firstByte,
			ClientIP:         clientIP,
			APIKeyName:       key.Name,
		}

		if res.ok {
			entry.OK = true
			_ = s.db.InsertLog(entry)
			lastLogID = entry.ID
			committed = true
			serr := s.writeSuccess(w, res, upstreamBody, meta, peek.Stream, ch)
			s.recordUsage(entry.ID, meta)
			if serr != nil {
				// The response already started; record what really happened.
				entry.OK = false
				status := http.StatusBadGateway
				msg := "stream interrupted: " + trimErr(serr)
				clientGone := errors.Is(serr, context.Canceled) || r.Context().Err() != nil
				if clientGone {
					status = 499
					msg = "client closed the connection"
				}
				entry.Err = msg
				_ = s.db.UpdateLogFailure(entry.ID, status, msg)
				if clientGone {
					s.logf("stream %s channel %d closed by client after %dms", entry.RequestID, ch.ID, latency)
				} else if !manualMode {
					_, _ = s.db.RecordFailure(ch.ID, entry.Err, threshold, cooldown, false)
				}
			} else if !manualMode {
				_ = s.db.RecordSuccess(ch.ID)
			}
			break
		}

		entry.Err = capText(errText, 1000)
		if entry.StatusCode == 0 {
			entry.StatusCode = 502
		}

		switch res.kind {
		case kindClient:
			// The channel is fine, the request itself is bad: pass it through.
			_ = s.db.InsertLog(entry)
			lastLogID = entry.ID
			writeRaw(w, res, upstreamBody)
			committed = true

		case kindManual:
			_ = s.db.InsertLog(entry)
			lastLogID = entry.ID
			if res.quota {
				s.alertQuota(ch, entry.StatusCode, errText)
			}
			if !manualMode {
				_, _ = s.db.RecordFailure(ch.ID, errText, threshold, cooldown, true)
				s.logf("channel %d (%s) requires manual recovery: %s", ch.ID, ch.Name, errText)
			}

		default: // recoverable
			_ = s.db.InsertLog(entry)
			lastLogID = entry.ID
			if !manualMode {
				updated, ferr := s.db.RecordFailure(ch.ID, errText, threshold, cooldown, false)
				if ferr == nil && updated != nil && updated.Status != store.StatusActive {
					s.logf("channel %d (%s) demoted after %d consecutive failures", ch.ID, ch.Name, updated.ConsecutiveFails)
				}
			}
		}

		lastStatus = res.status
		lastBody = upstreamBody
		lastErrMsg = errText

		if committed {
			break
		}
		if r.Context().Err() != nil {
			return
		}
	}

	if lastLogID > 0 {
		_ = s.db.SetLogFinal(lastLogID, true)
	}

	if !committed {
		status := lastStatus
		if status < 400 {
			status = http.StatusBadGateway
		}
		if lastErrMsg == "" {
			lastErrMsg = "all channels failed"
		}
		if len(lastBody) > 0 && json.Valid(lastBody) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write(lastBody)
		} else {
			openAIError(w, status, "upstream_error", lastErrMsg)
		}
	}
	s.logf("relay %s model=%s stream=%v attempts<=%d ok=%v took=%dms", r.URL.Path, peek.Model, peek.Stream, maxAttempts, committed, time.Since(start).Milliseconds())
}

func (s *Server) serveModels(w http.ResponseWriter) {
	public := s.db.GetSetting("public_model", "")
	var models []string
	if public != "" {
		models = []string{public}
	} else {
		models, _ = s.db.AvailableModels()
	}
	type m struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	out := make([]m, 0, len(models))
	now := time.Now().Unix()
	for _, name := range models {
		out = append(out, m{ID: name, Object: "model", Created: now, OwnedBy: "apihub"})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": out})
}

type callResult struct {
	status  int
	kind    string // ok | recoverable | manual | client
	quota   bool   // manual failure caused by exhausted balance
	ok      bool
	ctype   string
	headers http.Header
	body    io.ReadCloser
	data    []byte
	errMsg  string
}

const (
	kindRecoverable = "recoverable"
	kindManual      = "manual"
	kindClient      = "client"
	kindOK          = "ok"
)

var manualMarkers = []string{
	"insufficient_quota", "insufficient quota", "insufficient_balance", "insufficient balance",
	"insufficient_user_quota", "余额不足", "余额已用尽", "额度不足", "quota_exceeded",
	"exceeded your current quota", "billing_hard_limit_reached", "billing_not_active",
	"account_deactivated", "account has been deactivated", "invalid_api_key", "invalid api key",
	"incorrect api key", "api key not valid", "no available account", "model_not_found",
	"model not found", "the model does not exist", "无效的令牌", "令牌已过期", "无权访问", "已被封禁",
}

var recoverableMarkers = []string{
	"rate limit", "rate_limit", "too many requests", "overloaded", "temporarily",
	"timeout", "timed out", "server error", "internal error", "try again", "unavailable",
	"connection reset", "eof", "502", "503", "504", "请求过于频繁", "超时", "稍后重试",
}

var quotaMarkers = []string{
	"insufficient_quota", "insufficient quota", "insufficient_balance", "insufficient balance",
	"insufficient_user_quota", "余额不足", "余额已用尽", "额度不足", "quota_exceeded",
	"exceeded your current quota", "billing_hard_limit_reached", "billing_not_active",
	"payment required", "account balance",
}

func matches(text string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(text, strings.ToLower(m)) {
			return true
		}
	}
	return false
}

// classify maps an upstream result to ok / recoverable / manual / client and
// reports whether a manual failure is caused by exhausted balance, so the
// caller can send an alert.
func classify(status int, body []byte) (string, bool) {
	if status >= 200 && status < 300 {
		return kindOK, false
	}
	text := strings.ToLower(string(body))
	quota := matches(text, quotaMarkers)
	if matches(text, manualMarkers) {
		return kindManual, quota
	}
	switch status {
	case 401, 402, 403, 404:
		return kindManual, status == 402 || quota
	case 408, 409, 425, 429, 500, 502, 503, 504, 520, 521, 522, 523, 524, 529:
		return kindRecoverable, false
	}
	if status >= 500 {
		return kindRecoverable, false
	}
	if matches(text, recoverableMarkers) {
		return kindRecoverable, false
	}
	if status >= 400 {
		return kindClient, false
	}
	return kindRecoverable, false
}

// callChannel performs one upstream call. For streaming requests it returns
// without consuming the body; the caller streams it. For non-streaming it
// returns the whole body.
func (s *Server) callChannel(r *http.Request, ch *store.Channel, body []byte, reqModel string, meta *relayMeta, reqID string) (*callResult, []byte, string) {
	upBody := body
	var peek struct {
		Model         string          `json:"model"`
		Stream        bool            `json:"stream"`
		StreamOptions json.RawMessage `json:"stream_options"`
	}
	_ = json.Unmarshal(body, &peek)

	needRewrite := peek.Model != ch.EffectiveModel()
	if peek.Stream && strings.Contains(r.URL.Path, "chat/completions") {
		needRewrite = true
	}
	if needRewrite {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(body, &raw); err == nil {
			raw["model"], _ = json.Marshal(ch.EffectiveModel())
			if peek.Stream && strings.Contains(r.URL.Path, "chat/completions") {
				opts := map[string]json.RawMessage{}
				if len(peek.StreamOptions) > 0 {
					_ = json.Unmarshal(peek.StreamOptions, &opts)
				}
				if _, ok := opts["include_usage"]; !ok {
					opts["include_usage"] = json.RawMessage("true")
				}
				raw["stream_options"], _ = json.Marshal(opts)
			}
			if b, err := json.Marshal(raw); err == nil {
				upBody = b
			}
		}
	}

	upReq, err := http.NewRequestWithContext(r.Context(), r.Method, joinURL(ch.BaseURL, r.URL.Path), bytes.NewReader(upBody))
	if err != nil {
		return &callResult{status: 502, kind: kindRecoverable}, nil, err.Error()
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Accept", "application/json, text/event-stream")
	upReq.Header.Set("Authorization", "Bearer "+ch.APIKey)
	upReq.Header.Set("User-Agent", "apihub/1.0")
	upReq.Header.Set("X-Request-Id", reqID)
	if beta := r.Header.Get("OpenAI-Beta"); beta != "" {
		upReq.Header.Set("OpenAI-Beta", beta)
	}
	if q := r.URL.RawQuery; q != "" {
		upReq.URL.RawQuery = q
	}

	ctx := r.Context()
	var cancel context.CancelFunc
	if peek.Stream {
		ctx, cancel = context.WithTimeout(ctx, time.Duration(s.db.GetSettingInt("stream_timeout_seconds", 600))*time.Second)
	} else {
		ctx, cancel = context.WithTimeout(ctx, time.Duration(s.db.GetSettingInt("request_timeout_seconds", 300))*time.Second)
	}
	// Streaming hands the body to the caller, so the context must stay alive
	// until the copy finishes; only cancel on the non-streaming paths.
	streaming := false
	defer func() {
		if !streaming {
			cancel()
		}
	}()
	upReq = upReq.WithContext(ctx)

	resp, err := s.client.Do(upReq)
	if err != nil {
		if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
			return &callResult{status: 499, kind: kindClient}, nil, "client canceled"
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return &callResult{status: 504, kind: kindRecoverable}, nil, "upstream timeout: " + trimErr(err)
		}
		return &callResult{status: 502, kind: kindRecoverable}, nil, "upstream unreachable: " + trimErr(err)
	}

	res := &callResult{status: resp.StatusCode, ctype: resp.Header.Get("Content-Type"), headers: resp.Header}
	isSSE := strings.Contains(res.ctype, "text/event-stream")

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if isSSE {
			br := bufio.NewReaderSize(resp.Body, 64<<10)
			pre, isErr, msg := peekSSE(br)
			if isErr {
				_ = resp.Body.Close()
				kind, quota := classify(http.StatusBadGateway, []byte(msg))
				status := 502
				if kind == kindManual {
					status = 402
				}
				return &callResult{status: status, kind: kind, quota: quota}, []byte(msg), msg
			}
			res.kind, res.ok = kindOK, true
			streaming = true
			res.body = &multiReadCloser{
				Reader: io.MultiReader(bytes.NewReader(pre), br),
				Closer: closeBoth{a: resp.Body, b: closeFunc(cancel)},
			}
			return res, nil, ""
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		_ = resp.Body.Close()
		if rerr != nil {
			return &callResult{status: 502, kind: kindRecoverable}, nil, "read upstream body: " + trimErr(rerr)
		}
		// Some relays answer 200 with an error payload; treat that as a failure.
		if _, msg, isErr := detectEmbeddedError(data); isErr {
			kind, quota := classify(http.StatusBadGateway, []byte(msg))
			status := 502
			if kind == kindManual {
				status = 402
			}
			return &callResult{status: status, kind: kind, quota: quota}, data, msg
		}
		parseUsageJSON(data, meta)
		res.kind, res.ok, res.data = kindOK, true, data
		return res, data, ""
	}

	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	kind, quota := classify(resp.StatusCode, data)
	res.kind, res.quota = kind, quota
	if len(data) > 0 && !isSSE {
		if msg := extractError(data); msg != "" {
			res.errMsg = msg
		}
	}
	if res.errMsg == "" {
		res.errMsg = "upstream returned HTTP " + strconv.Itoa(resp.StatusCode)
	}
	return res, data, res.errMsg
}

type multiReadCloser struct {
	io.Reader
	io.Closer
}

type closeBoth struct {
	a, b io.Closer
}

func (c closeBoth) Close() error {
	err := c.a.Close()
	_ = c.b.Close()
	return err
}

type closeFunc func()

func (f closeFunc) Close() error { f(); return nil }

// peekSSE reads until the first SSE data payload so a 200-with-error stream can
// still trigger a failover before any byte reaches the client.
func peekSSE(br *bufio.Reader) ([]byte, bool, string) {
	var buf bytes.Buffer
	for buf.Len() < 64<<10 {
		line, err := br.ReadBytes('\n')
		buf.Write(line)
		t := bytes.TrimSpace(line)
		if bytes.HasPrefix(t, []byte("data:")) {
			p := bytes.TrimSpace(t[5:])
			if len(p) > 0 && p[0] == '{' {
				var probe struct {
					Error   json.RawMessage   `json:"error"`
					Choices []json.RawMessage `json:"choices"`
				}
				if json.Unmarshal(p, &probe) == nil {
					if len(probe.Error) > 0 && string(probe.Error) != "null" && len(probe.Choices) == 0 {
						return buf.Bytes(), true, extractError(p)
					}
					return buf.Bytes(), false, ""
				}
			}
			if bytes.Equal(p, []byte("[DONE]")) {
				return buf.Bytes(), false, ""
			}
		}
		if err != nil {
			return buf.Bytes(), false, ""
		}
	}
	return buf.Bytes(), false, ""
}

func (s *Server) writeSuccess(w http.ResponseWriter, res *callResult, body []byte, meta *relayMeta, streamReq bool, ch *store.Channel) error {
	w.Header().Set("X-Apihub-Channel", strconv.FormatInt(ch.ID, 10))
	if res.ctype != "" {
		w.Header().Set("Content-Type", res.ctype)
	}
	if res.body != nil {
		defer res.body.Close()
		return s.streamThrough(w, res.body, meta)
	}
	w.WriteHeader(http.StatusOK)
	_, err := w.Write(body)
	return err
}

func writeRaw(w http.ResponseWriter, res *callResult, body []byte) {
	if res.ctype != "" {
		w.Header().Set("Content-Type", res.ctype)
	}
	w.WriteHeader(res.status)
	_, _ = w.Write(body)
}

// recordUsage backfills tokens and first-byte timing that streaming only
// learns while the body is being copied to the client.
func (s *Server) recordUsage(id int64, meta *relayMeta) {
	if id == 0 || (meta.prompt == 0 && meta.completion == 0 && meta.total == 0 && meta.firstByte == 0) {
		return
	}
	_ = s.db.UpdateLogUsage(id, meta.prompt, meta.completion, meta.total, meta.firstByte)
}

// streamThrough copies SSE bytes to the client while collecting usage.
func (s *Server) streamThrough(w http.ResponseWriter, r io.Reader, meta *relayMeta) error {
	start := time.Now()
	flusher, _ := w.(http.Flusher)
	w.WriteHeader(http.StatusOK)
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			if meta.firstByte == 0 {
				meta.firstByte = time.Since(start).Milliseconds()
			}
			if _, werr := w.Write(line); werr != nil {
				if meta.finish {
					return nil
				}
				return werr
			}
			if flusher != nil {
				flusher.Flush()
			}
			trimmed := bytes.TrimSpace(line)
			if bytes.HasPrefix(trimmed, []byte("data:")) {
				payload := bytes.TrimSpace(trimmed[5:])
				if bytes.Equal(payload, []byte("[DONE]")) {
					meta.finish = true
				} else if len(payload) > 0 && payload[0] == '{' {
					parseUsageJSON(payload, meta)
					if hasFinishReason(payload) {
						meta.finish = true
					}
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			// Clients often stop reading as soon as the final chunk arrives,
			// without waiting for [DONE]; treat that as a completed stream.
			if errors.Is(err, context.Canceled) && meta.finish {
				return nil
			}
			return err
		}
	}
}

func hasFinishReason(data []byte) bool {
	var v struct {
		Choices []struct {
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return false
	}
	for _, c := range v.Choices {
		if c.FinishReason != nil && *c.FinishReason != "" {
			return true
		}
	}
	return false
}

func parseUsageJSON(data []byte, meta *relayMeta) {
	var v struct {
		Usage *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
			InputTokens      int64 `json:"input_tokens"`
			OutputTokens     int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &v); err != nil || v.Usage == nil {
		return
	}
	p, c := v.Usage.PromptTokens, v.Usage.CompletionTokens
	if p == 0 && v.Usage.InputTokens > 0 {
		p = v.Usage.InputTokens
	}
	if c == 0 && v.Usage.OutputTokens > 0 {
		c = v.Usage.OutputTokens
	}
	if p > 0 || c > 0 {
		meta.prompt, meta.completion = p, c
		meta.total = v.Usage.TotalTokens
		if meta.total == 0 {
			meta.total = p + c
		}
	}
}

func detectEmbeddedError(data []byte) (json.RawMessage, string, bool) {
	var v struct {
		Error   json.RawMessage   `json:"error"`
		Success *bool             `json:"success"`
		Message string            `json:"message"`
		Choices []json.RawMessage `json:"choices"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return nil, "", false
	}
	hasErr := len(v.Error) > 0 && string(v.Error) != "null" && string(v.Error) != `""` && string(v.Error) != "{}"
	if hasErr && len(v.Choices) == 0 {
		return v.Error, extractError(data), true
	}
	if v.Success != nil && !*v.Success && len(v.Choices) == 0 {
		msg := v.Message
		if msg == "" {
			msg = extractError(data)
		}
		return nil, msg, true
	}
	return nil, "", false
}

func extractError(data []byte) string {
	var v struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
		Detail  string          `json:"detail"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		s := strings.TrimSpace(string(data))
		if len(s) > 300 {
			s = s[:300]
		}
		return s
	}
	if len(v.Error) > 0 && string(v.Error) != "null" {
		var s string
		if json.Unmarshal(v.Error, &s) == nil && s != "" {
			return s
		}
		var obj struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
			Type    string `json:"type"`
		}
		if json.Unmarshal(v.Error, &obj) == nil {
			msg := obj.Message
			if msg == "" {
				msg = obj.Type
			}
			return msg
		}
		return string(v.Error)
	}
	if v.Message != "" {
		return v.Message
	}
	return v.Detail
}

func (s *Server) apiKeyFromRequest(r *http.Request) (*store.APIKey, error) {
	auth := r.Header.Get("Authorization")
	token := ""
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		token = strings.TrimSpace(auth[7:])
	}
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	if token == "" {
		return nil, errors.New("missing key")
	}
	k, err := s.db.FindAPIKey(token)
	if err != nil {
		return nil, err
	}
	s.db.TouchAPIKey(k.ID)
	return k, nil
}

func joinURL(base, path string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(base, "/v1") && (path == "/v1" || strings.HasPrefix(path, "/v1/")) {
		if path == "/v1" {
			return base
		}
		base = strings.TrimSuffix(base, "/v1")
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return base + path
}

func openAIError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": "apihub_error", "code": code},
	})
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func clientIPOf(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func trimErr(err error) string {
	s := err.Error()
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func capText(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
