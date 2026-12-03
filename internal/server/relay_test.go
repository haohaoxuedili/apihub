package server

import "testing"

func TestClassify(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"ok", 200, `{"choices":[]}`, kindOK},
		{"rate limit", 429, `{"error":{"message":"Rate limit reached"}}`, kindRecoverable},
		{"server error", 500, `{"error":{"message":"internal"}}`, kindRecoverable},
		{"bad gateway", 502, ``, kindRecoverable},
		{"overloaded body on 400", 400, `{"error":{"message":"server overloaded, try again"}}`, kindRecoverable},
		{"unauthorized", 401, `{"error":{"message":"bad key"}}`, kindManual},
		{"payment required", 402, `{"error":{"message":"no balance"}}`, kindManual},
		{"forbidden", 403, `{"error":{"message":"region blocked"}}`, kindManual},
		{"not found", 404, `{"error":{"message":"no route"}}`, kindManual},
		{"quota on 400", 400, `{"error":{"message":"insufficient_quota: 余额不足"}}`, kindManual},
		{"model missing", 400, `{"error":{"message":"The model does not exist"}}`, kindManual},
		{"bad request", 400, `{"error":{"message":"messages is required"}}`, kindClient},
		{"unprocessable", 422, `{"error":{"message":"invalid field"}}`, kindClient},
		{"unknown 5xx", 599, ``, kindRecoverable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classify(tc.status, []byte(tc.body)); got != tc.want {
				t.Fatalf("classify(%d, %q) = %q, want %q", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

func TestJoinURL(t *testing.T) {
	cases := []struct{ base, path, want string }{
		{"https://api.example.com", "/v1/chat/completions", "https://api.example.com/v1/chat/completions"},
		{"https://api.example.com/", "/v1/chat/completions", "https://api.example.com/v1/chat/completions"},
		{"https://api.example.com/v1", "/v1/chat/completions", "https://api.example.com/v1/chat/completions"},
		{"https://api.example.com/v1/", "/v1/chat/completions", "https://api.example.com/v1/chat/completions"},
		{"https://api.example.com/openai/v1", "/v1/models", "https://api.example.com/openai/v1/models"},
		{"https://api.example.com/v1", "/v1", "https://api.example.com/v1"},
		{" https://api.example.com/v1 ", "/v1/embeddings", "https://api.example.com/v1/embeddings"},
		{"https://api.example.com/v3", "/v1/models", "https://api.example.com/v3/v1/models"},
	}
	for _, tc := range cases {
		if got := joinURL(tc.base, tc.path); got != tc.want {
			t.Errorf("joinURL(%q, %q) = %q, want %q", tc.base, tc.path, got, tc.want)
		}
	}
}

func TestCSVCell(t *testing.T) {
	cases := map[string]string{
		"normal":    "normal",
		"":          "",
		"=cmd|' /C": "'=cmd|' /C",
		"+1":        "'+1",
		"-1":        "'-1",
		"@SUM(A1)":  "'@SUM(A1)",
		"余额不足":      "余额不足",
	}
	for in, want := range cases {
		if got := csvCell(in); got != want {
			t.Errorf("csvCell(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMaskSecret(t *testing.T) {
	if got := maskSecret("short"); got != "••••••••" {
		t.Errorf("short secret not masked: %q", got)
	}
	got := maskSecret("sk-abcdefghijklmnop")
	if got != "sk-abc…mnop" {
		t.Errorf("maskSecret = %q", got)
	}
}
