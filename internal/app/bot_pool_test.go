package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/6Kmfi6HP/opencode2api/internal/config"
)

func TestClientAPIKeyEnforcement(t *testing.T) {
	oldSnap := config.Get()
	t.Cleanup(func() { config.Update(func(s *config.Snapshot) { *s = oldSnap }) })

	config.Update(func(s *config.Snapshot) {
		s.ClientAPIKeys = []string{"rhq_bot_secret_123"}
		s.RequireAPIKey = true
	})

	// Missing key -> 401
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	if _, ok := authorizeClientRequest(rec, req); ok || rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing key status = %d ok=%v, want 401 false", rec.Code, ok)
	}

	// "public" placeholder rejected when API keys are required
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer public")
	if _, ok := authorizeClientRequest(rec, req); ok || rec.Code != http.StatusUnauthorized {
		t.Fatalf("public key status = %d ok=%v, want 401 false", rec.Code, ok)
	}

	// Valid gateway client key -> allowed & mapped to public upstream tier
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer rhq_bot_secret_123")
	auth, ok := authorizeClientRequest(rec, req)
	if !ok {
		t.Fatalf("valid key rejected: status=%d", rec.Code)
	}
	if auth.Mode != AuthRoutePublic || auth.Token != "" {
		t.Fatalf("client key auth = %+v, want AuthRoutePublic with empty upstream token", auth)
	}
	if !strings.HasPrefix(auth.Source, "client_key:") {
		t.Fatalf("client key source = %q, want client_key: prefix", auth.Source)
	}
}

func TestBotModeDefaultsAndCacheKey(t *testing.T) {
	oldSnap := config.Get()
	t.Cleanup(func() { config.Update(func(s *config.Snapshot) { *s = oldSnap }) })

	config.Update(func(s *config.Snapshot) {
		s.DefaultReasoningEffort = "medium"
		s.BotMode = true
	})

	tempChat := 0.7
	chatBody := convertRequest(&OpenAIRequest{
		Model:       "deepseek-v4.1-flash-free",
		Temperature: &tempChat,
		Messages:    []Message{{Role: "user", Content: "hi"}},
	})
	if chatBody["reasoning_effort"] != "medium" {
		t.Fatalf("default chat reasoning_effort = %v, want medium", chatBody["reasoning_effort"])
	}

	tempZero := 0.0
	classifierBody := convertRequest(&OpenAIRequest{
		Model:       "deepseek-v4.1-flash-free",
		Temperature: &tempZero,
		Messages:    []Message{{Role: "user", Content: "classify"}},
	})
	if classifierBody["reasoning_effort"] != "low" {
		t.Fatalf("temp=0 classifier reasoning_effort = %v, want low", classifierBody["reasoning_effort"])
	}

	k1 := contentPromptCacheKey(map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "You are Blink."},
			map[string]any{"role": "user", "content": "hello one"},
		},
	})
	k2 := contentPromptCacheKey(map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "You are Blink."},
			map[string]any{"role": "user", "content": "completely different user question"},
		},
	})
	if k1 == "" || k1 != k2 {
		t.Fatalf("bot mode prompt_cache_key differed across users: %q vs %q", k1, k2)
	}
	k3 := contentPromptCacheKey(map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "You are Another Bot."},
			map[string]any{"role": "user", "content": "hello one"},
		},
	})
	if k3 == "" || k3 == k1 {
		t.Fatalf("different bot system prompts should produce distinct cache keys: %q vs %q", k1, k3)
	}

	botAuth := UpstreamAuth{Mode: AuthRoutePublic, Source: "client_key:0"}
	sk1 := stickyKeyForRequest(botAuth, map[string]any{"user": "blush:ch1:u1", "prompt_cache_key": k1}, nil, "oc1")
	sk2 := stickyKeyForRequest(botAuth, map[string]any{"user": "blush:ch1:u2", "prompt_cache_key": k1}, nil, "oc2")
	if sk1 == sk2 {
		t.Fatalf("bot mode sticky keys should spread distinct users across exits: %q vs %q", sk1, sk2)
	}
}

func TestProxyHealthSkipsBurnedAndRechecks(t *testing.T) {
	oldSnap := config.Get()
	t.Cleanup(func() { config.Update(func(s *config.Snapshot) { *s = oldSnap }) })

	proxyHealthMu.Lock()
	oldHealth := proxyHealthMap
	proxyHealthMap = map[string]*proxyHealthEntry{}
	proxyHealthMu.Unlock()
	t.Cleanup(func() {
		proxyHealthMu.Lock()
		proxyHealthMap = oldHealth
		proxyHealthMu.Unlock()
	})

	alertQueueMu.Lock()
	alertQueue = nil
	alertQueueMu.Unlock()
	config.Update(func(s *config.Snapshot) {
		s.DiscordWebhookURL = "https://discord.com/api/webhooks/test/token"
	})

	proxies := []Socks5Proxy{
		{Name: "surfshark", Addr: "127.0.0.1:1080"},
		{Name: "surfshark-2", Addr: "127.0.0.1:1081"},
		{Name: "surfshark-3", Addr: "127.0.0.1:1082"},
	}
	syncProxyHealthPool(proxies)

	h := http.Header{}
	h.Set("Retry-After", "600")
	markProxyRateLimited(proxies[0], h, []byte(`{"error":{"type":"FreeUsageLimitError"}}`), false)
	markProxyDead(proxies[1], context.DeadlineExceeded, false)

	idx, healthy := selectHealthyProxyIndex(proxies, 0)
	if !healthy || idx != 2 {
		t.Fatalf("selectHealthyProxyIndex = (%d, %v), want (2, true)", idx, healthy)
	}

	// Simulate cooldown expiry & auto-recheck lifting proxies[0]
	proxyHealthMu.Lock()
	proxyHealthMap[proxies[0].Addr].CooldownUntil = time.Now().Add(-1 * time.Second)
	proxyHealthMap[proxies[1].Addr].CooldownUntil = time.Now().Add(5 * time.Minute)
	proxyHealthMu.Unlock()

	oldProbe := proxyProbeFunc
	proxyProbeFunc = func(ctx context.Context, proxy Socks5Proxy) (int, http.Header, []byte, error) {
		return http.StatusOK, http.Header{}, []byte("data: [DONE]\n\n"), nil
	}
	t.Cleanup(func() { proxyProbeFunc = oldProbe })

	socks5Mu.Lock()
	oldProxies := socks5Proxies
	socks5Proxies = proxies
	socks5Mu.Unlock()
	t.Cleanup(func() {
		socks5Mu.Lock()
		socks5Proxies = oldProxies
		socks5Mu.Unlock()
	})

	recheckExpiredProxies(context.Background())
	if !isProxyHealthy(proxies[0].Addr) {
		t.Fatalf("expected %s to recover after 200 probe", proxies[0].Addr)
	}

	alertQueueMu.Lock()
	events := append([]nodeAlertEvent(nil), alertQueue...)
	alertQueue = nil
	alertQueueMu.Unlock()
	if len(events) < 3 {
		t.Fatalf("expected cooldown, dead, and recovered events, got %d", len(events))
	}

	summary, entries := proxyPoolHealthSnapshot()
	payload := buildBlushNodeWebhookPayload(events, summary, entries)
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal webhook payload: %v", err)
	}
	if payload["flags"] != discordComponentsV2Flag {
		t.Fatalf("flags = %v, want %d", payload["flags"], discordComponentsV2Flag)
	}
	if !strings.Contains(string(raw), `"accent_color":2829617`) {
		t.Fatalf("payload missing blush invisible accent 0x2B2D31: %s", string(raw))
	}
}
