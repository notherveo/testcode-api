package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/6Kmfi6HP/opencode2api/internal/config"
)

type proxyHealthState string

const (
	proxyStateHealthy     proxyHealthState = "healthy"
	proxyStateCooldown429 proxyHealthState = "cooldown_429"
	proxyStateDead        proxyHealthState = "dead"

	defaultRateLimitCooldown = 30 * time.Minute
	minRecheckCooldown       = 2 * time.Minute
	maxDeadCooldown          = 30 * time.Minute
	healthRecheckInterval    = 15 * time.Second
	webhookFlushInterval     = 5 * time.Second
	maxConcurrentRechecks    = 4
	blushInvisibleAccent     = 0x2B2D31
	discordComponentsV2Flag  = 1 << 15 // 32768
)

type proxyHealthEntry struct {
	Name          string           `json:"name"`
	Addr          string           `json:"addr"`
	State         proxyHealthState `json:"state"`
	CooldownUntil time.Time        `json:"cooldown_until,omitempty"`
	ResetText     string           `json:"reset_text,omitempty"`
	LastError     string           `json:"last_error,omitempty"`
	FailCount     int              `json:"fail_count"`
	LastCheckedAt time.Time        `json:"last_checked_at,omitempty"`
	LastOKAt      time.Time        `json:"last_ok_at,omitempty"`
	recheckActive bool
}

type nodeAlertKind string

const (
	alertNodeCooldown     nodeAlertKind = "cooldown"
	alertNodeDead         nodeAlertKind = "dead"
	alertNodeStillLimited nodeAlertKind = "still_limited"
	alertNodeRecovered    nodeAlertKind = "recovered"
)

type nodeAlertEvent struct {
	Kind       nodeAlertKind
	ProxyName  string
	ProxyAddr  string
	CooldownIn time.Duration
	ResetText  string
	Reason     string
	Timestamp  time.Time
}

type proxyPoolSummary struct {
	Total     int `json:"total"`
	Healthy   int `json:"healthy"`
	Cooldown  int `json:"cooldown"`
	Dead      int `json:"dead"`
	InFlight  int `json:"recheck_in_flight"`
}

var (
	proxyHealthMu     sync.RWMutex
	proxyHealthMap    = map[string]*proxyHealthEntry{}
	proxyMonitorOnce  sync.Once
	proxyProbeFunc    = defaultProbeProxyLifted
	webhookPostClient = &http.Client{Timeout: 12 * time.Second}

	alertQueueMu sync.Mutex
	alertQueue   []nodeAlertEvent
)

func proxyDisplayLabel(p Socks5Proxy) string {
	if n := strings.TrimSpace(p.Name); n != "" {
		return n
	}
	return p.Addr
}

func syncProxyHealthPool(proxies []Socks5Proxy) {
	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()

	keep := make(map[string]bool, len(proxies))
	for _, p := range proxies {
		keep[p.Addr] = true
		if entry, ok := proxyHealthMap[p.Addr]; ok {
			if p.Name != "" {
				entry.Name = p.Name
			}
			continue
		}
		proxyHealthMap[p.Addr] = &proxyHealthEntry{
			Name:  proxyDisplayLabel(p),
			Addr:  p.Addr,
			State: proxyStateHealthy,
		}
	}
	for addr := range proxyHealthMap {
		if !keep[addr] {
			delete(proxyHealthMap, addr)
		}
	}
}

func isProxyHealthy(addr string) bool {
	if strings.TrimSpace(addr) == "" {
		return true
	}
	proxyHealthMu.RLock()
	entry, ok := proxyHealthMap[addr]
	if !ok {
		proxyHealthMu.RUnlock()
		return true
	}
	healthy := entry.State == proxyStateHealthy
	proxyHealthMu.RUnlock()
	return healthy
}

func hasAnyHealthyProxy(proxies []Socks5Proxy) bool {
	for _, p := range proxies {
		if isProxyHealthy(p.Addr) {
			return true
		}
	}
	return false
}

// selectHealthyProxyIndex returns the first healthy proxy index starting at
// startIdx. If every proxy is currently in cooldown or dead, it picks the one
// whose cooldown expires soonest so requests degrade gracefully.
func selectHealthyProxyIndex(proxies []Socks5Proxy, startIdx int) (int, bool) {
	n := len(proxies)
	if n == 0 {
		return -1, false
	}
	if startIdx < 0 {
		startIdx = 0
	}
	startIdx %= n

	proxyHealthMu.RLock()
	defer proxyHealthMu.RUnlock()

	bestFallback := startIdx
	var earliest time.Time

	for offset := 0; offset < n; offset++ {
		idx := (startIdx + offset) % n
		addr := proxies[idx].Addr
		entry, ok := proxyHealthMap[addr]
		if !ok || entry.State == proxyStateHealthy {
			return idx, true
		}
		if earliest.IsZero() || (!entry.CooldownUntil.IsZero() && entry.CooldownUntil.Before(earliest)) {
			earliest = entry.CooldownUntil
			bestFallback = idx
		}
	}
	return bestFallback, false
}

func markProxySuccess(proxy Socks5Proxy) {
	if strings.TrimSpace(proxy.Addr) == "" {
		return
	}
	now := time.Now()
	var recovered *nodeAlertEvent

	proxyHealthMu.Lock()
	entry, ok := proxyHealthMap[proxy.Addr]
	if !ok {
		entry = &proxyHealthEntry{Name: proxyDisplayLabel(proxy), Addr: proxy.Addr}
		proxyHealthMap[proxy.Addr] = entry
	}
	wasDown := entry.State != proxyStateHealthy
	prevState := entry.State
	entry.Name = proxyDisplayLabel(proxy)
	entry.State = proxyStateHealthy
	entry.CooldownUntil = time.Time{}
	entry.ResetText = ""
	entry.LastError = ""
	entry.FailCount = 0
	entry.LastOKAt = now
	entry.LastCheckedAt = now
	entry.recheckActive = false
	if wasDown {
		recovered = &nodeAlertEvent{
			Kind:      alertNodeRecovered,
			ProxyName: entry.Name,
			ProxyAddr: entry.Addr,
			Reason:    fmt.Sprintf("Recovered from %s", prevState),
			Timestamp: now,
		}
	}
	proxyHealthMu.Unlock()

	if recovered != nil {
		enqueueNodeAlert(*recovered)
	}
}

func computeCooldownFrom429(header http.Header, body []byte, now time.Time) (time.Time, string) {
	until, formatted := extractRateLimitResetTime(header, body)
	if until.IsZero() || !until.After(now) {
		until = now.Add(defaultRateLimitCooldown)
	}
	diff := until.Sub(now).Round(time.Second)
	if diff < time.Minute {
		diff = minRecheckCooldown
		until = now.Add(diff)
	}
	if formatted == "" {
		formatted = fmt.Sprintf("in %s", formatShortDuration(diff))
	}
	return until, formatted
}

func markProxyRateLimited(proxy Socks5Proxy, header http.Header, body []byte, fromRecheck bool) {
	if strings.TrimSpace(proxy.Addr) == "" {
		return
	}
	now := time.Now()
	until, resetText := computeCooldownFrom429(header, body, now)
	cooldownFor := until.Sub(now)
	errMsg := extractUpstreamErrorMessage(body)
	if errMsg == "" {
		errMsg = "429 FreeUsageLimitError"
	}

	var evt *nodeAlertEvent
	proxyHealthMu.Lock()
	entry, ok := proxyHealthMap[proxy.Addr]
	if !ok {
		entry = &proxyHealthEntry{Name: proxyDisplayLabel(proxy), Addr: proxy.Addr}
		proxyHealthMap[proxy.Addr] = entry
	}
	prevState := entry.State
	entry.Name = proxyDisplayLabel(proxy)
	entry.State = proxyStateCooldown429
	entry.CooldownUntil = until
	entry.ResetText = resetText
	entry.LastError = truncateKeyErr(errMsg)
	entry.FailCount++
	entry.LastCheckedAt = now
	entry.recheckActive = false

	if fromRecheck {
		evt = &nodeAlertEvent{
			Kind:       alertNodeStillLimited,
			ProxyName:  entry.Name,
			ProxyAddr:  entry.Addr,
			CooldownIn: cooldownFor,
			ResetText:  resetText,
			Reason:     "Rate limit still active after auto-check",
			Timestamp:  now,
		}
	} else if prevState != proxyStateCooldown429 {
		evt = &nodeAlertEvent{
			Kind:       alertNodeCooldown,
			ProxyName:  entry.Name,
			ProxyAddr:  entry.Addr,
			CooldownIn: cooldownFor,
			ResetText:  resetText,
			Reason:     "429 FreeUsageLimitError",
			Timestamp:  now,
		}
	}
	proxyHealthMu.Unlock()

	if evt != nil {
		enqueueNodeAlert(*evt)
	}
}

func deadBackoffForFailures(fails int) time.Duration {
	switch {
	case fails <= 1:
		return 2 * time.Minute
	case fails == 2:
		return 5 * time.Minute
	case fails == 3:
		return 15 * time.Minute
	default:
		return maxDeadCooldown
	}
}

func markProxyDead(proxy Socks5Proxy, err error, fromRecheck bool) {
	if strings.TrimSpace(proxy.Addr) == "" {
		return
	}
	now := time.Now()
	errText := "transport failure"
	if err != nil {
		errText = truncateKeyErr(err.Error())
	}

	var evt *nodeAlertEvent
	proxyHealthMu.Lock()
	entry, ok := proxyHealthMap[proxy.Addr]
	if !ok {
		entry = &proxyHealthEntry{Name: proxyDisplayLabel(proxy), Addr: proxy.Addr}
		proxyHealthMap[proxy.Addr] = entry
	}
	prevState := entry.State
	entry.Name = proxyDisplayLabel(proxy)
	entry.FailCount++
	backoff := deadBackoffForFailures(entry.FailCount)
	until := now.Add(backoff)
	entry.State = proxyStateDead
	entry.CooldownUntil = until
	entry.ResetText = "in " + formatShortDuration(backoff)
	entry.LastError = errText
	entry.LastCheckedAt = now
	entry.recheckActive = false

	if prevState != proxyStateDead || (fromRecheck && entry.FailCount <= 2) {
		evt = &nodeAlertEvent{
			Kind:       alertNodeDead,
			ProxyName:  entry.Name,
			ProxyAddr:  entry.Addr,
			CooldownIn: backoff,
			ResetText:  entry.ResetText,
			Reason:     errText,
			Timestamp:  now,
		}
	}
	proxyHealthMu.Unlock()

	if evt != nil {
		enqueueNodeAlert(*evt)
	}
}

func enqueueNodeAlert(evt nodeAlertEvent) {
	if strings.TrimSpace(config.DiscordWebhookURL()) == "" {
		return
	}
	alertQueueMu.Lock()
	alertQueue = append(alertQueue, evt)
	alertQueueMu.Unlock()
}

func proxyPoolHealthSnapshot() (proxyPoolSummary, []proxyHealthEntry) {
	proxyHealthMu.RLock()
	defer proxyHealthMu.RUnlock()

	var summary proxyPoolSummary
	entries := make([]proxyHealthEntry, 0, len(proxyHealthMap))
	for _, e := range proxyHealthMap {
		summary.Total++
		switch e.State {
		case proxyStateHealthy:
			summary.Healthy++
		case proxyStateCooldown429:
			summary.Cooldown++
		case proxyStateDead:
			summary.Dead++
		}
		if e.recheckActive {
			summary.InFlight++
		}
		entries = append(entries, *e)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})
	return summary, entries
}

func startProxyHealthMonitor(ctx context.Context) {
	proxyMonitorOnce.Do(func() {
		go runProxyRecheckLoop(ctx)
		go runWebhookFlushLoop(ctx)
	})
}

func runProxyRecheckLoop(ctx context.Context) {
	ticker := time.NewTicker(healthRecheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			recheckExpiredProxies(ctx)
		}
	}
}

func runWebhookFlushLoop(ctx context.Context) {
	ticker := time.NewTicker(webhookFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			flushDiscordNodeAlerts(context.Background())
			return
		case <-ticker.C:
			flushDiscordNodeAlerts(ctx)
		}
	}
}

func dueProxiesForRecheck(limit int) []Socks5Proxy {
	now := time.Now()
	socks5Mu.RLock()
	proxies := append([]Socks5Proxy(nil), socks5Proxies...)
	socks5Mu.RUnlock()

	proxyHealthMu.Lock()
	defer proxyHealthMu.Unlock()

	due := make([]Socks5Proxy, 0, limit)
	for _, p := range proxies {
		if len(due) >= limit {
			break
		}
		entry, ok := proxyHealthMap[p.Addr]
		if !ok || entry.State == proxyStateHealthy || entry.recheckActive {
			continue
		}
		if !entry.CooldownUntil.IsZero() && now.Before(entry.CooldownUntil) {
			continue
		}
		entry.recheckActive = true
		due = append(due, p)
	}
	return due
}

func recheckExpiredProxies(ctx context.Context) {
	due := dueProxiesForRecheck(maxConcurrentRechecks)
	if len(due) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, p := range due {
		wg.Add(1)
		go func(proxy Socks5Proxy) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
			defer cancel()
			status, header, body, err := proxyProbeFunc(probeCtx, proxy)
			if err != nil {
				markProxyDead(proxy, err, true)
				slog.Warn("proxy recheck dead", "name", proxyDisplayLabel(proxy), "addr", proxy.Addr, "error", err)
				return
			}
			if status >= 200 && status < 300 {
				markProxySuccess(proxy)
				slog.Info("proxy recheck lifted", "name", proxyDisplayLabel(proxy), "addr", proxy.Addr, "status", status)
				return
			}
			if status == http.StatusTooManyRequests {
				markProxyRateLimited(proxy, header, body, true)
				slog.Info("proxy recheck still rate-limited", "name", proxyDisplayLabel(proxy), "addr", proxy.Addr)
				return
			}
			markProxyDead(proxy, fmt.Errorf("probe status %d", status), true)
		}(p)
	}
	wg.Wait()
}

// defaultProbeProxyLifted checks whether an exit IP can serve a 1-token
// completion on the real inference endpoint (since /zen/v1/models does not
// surface FreeUsageLimitError).
func defaultProbeProxyLifted(ctx context.Context, proxy Socks5Proxy) (int, http.Header, []byte, error) {
	modelID := "deepseek-v4.1-flash-free"
	modelMu.RLock()
	for _, m := range modelsCache {
		if isFreeModel(m.ID) && !strings.Contains(strings.ToLower(m.ID), "muse-spark") {
			modelID = m.ID
			break
		}
	}
	modelMu.RUnlock()

	bodyMap := map[string]any{
		"model": modelID,
		"messages": []any{
			map[string]any{"role": "user", "content": "ok"},
		},
		"max_completion_tokens": 1,
		"stream":                true,
	}
	state := initOCSession()
	baseURL := "https://opencode.ai"
	bases := getUpstreamBaseURLs()
	if len(bases) > 0 && bases[0] != "" {
		baseURL = bases[0]
	}
	req, err := buildOCRequestWithSubpathAndProject(
		modelID,
		bodyMap,
		UpstreamAuth{Mode: AuthRoutePublic, Source: "healthcheck"},
		false,
		baseURL,
		"chat/completions",
		newOCSessionID(),
		randomHex(40),
		state,
	)
	if err != nil {
		return 0, nil, nil, err
	}
	req = req.WithContext(ctx)
	client := getOrBuildProxyClient(proxy)
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	return resp.StatusCode, resp.Header, respBody, nil
}

func flushDiscordNodeAlerts(ctx context.Context) {
	webhookURL := strings.TrimSpace(config.DiscordWebhookURL())
	if webhookURL == "" {
		alertQueueMu.Lock()
		alertQueue = nil
		alertQueueMu.Unlock()
		return
	}

	alertQueueMu.Lock()
	if len(alertQueue) == 0 {
		alertQueueMu.Unlock()
		return
	}
	batch := alertQueue
	alertQueue = nil
	alertQueueMu.Unlock()

	summary, entries := proxyPoolHealthSnapshot()
	payload := buildBlushNodeWebhookPayload(batch, summary, entries)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		slog.Warn("discord webhook marshal failed", "error", err)
		return
	}

	target := webhookURL
	if strings.Contains(target, "?") {
		target += "&with_components=true"
	} else {
		target += "?with_components=true"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(bodyBytes))
	if err != nil {
		slog.Warn("discord webhook request build failed", "error", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := webhookPostClient.Do(req)
	if err != nil {
		slog.Warn("discord webhook post failed", "error", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if secs, parseErr := strconv.ParseFloat(ra, 64); parseErr == nil && secs > 0 && secs <= 10 {
				time.Sleep(time.Duration(secs * float64(time.Second)))
			}
		}
		slog.Warn("discord webhook rate-limited", "status", resp.StatusCode)
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		slog.Warn("discord webhook rejected payload", "status", resp.StatusCode, "body", string(errBody))
	}
}

// buildBlushNodeWebhookPayload formats a Discord Components V2 card following
// /blush's Swiss-editorial UI guidelines:
//   - invisible 0x2B2D31 container accent color
//   - 1 · header block (-# context · ### headline · -# subtext)
//   - 2 · exactly one separator
//   - 3 · <= 3 detail lines with bold values, ` · ` joins, code only for literals
//   - 4 · muted -# footer with no divider above it
func buildBlushNodeWebhookPayload(events []nodeAlertEvent, summary proxyPoolSummary, entries []proxyHealthEntry) map[string]any {
	var died, limited, stillLimited, recovered []nodeAlertEvent
	seen := map[string]bool{}
	for _, ev := range events {
		key := string(ev.Kind) + "|" + ev.ProxyAddr
		if seen[key] {
			continue
		}
		seen[key] = true
		switch ev.Kind {
		case alertNodeDead:
			died = append(died, ev)
		case alertNodeCooldown:
			limited = append(limited, ev)
		case alertNodeStillLimited:
			stillLimited = append(stillLimited, ev)
		case alertNodeRecovered:
			recovered = append(recovered, ev)
		}
	}

	headline := "Node Pool Update"
	switch {
	case len(recovered) > 0 && len(died) == 0 && len(limited) == 0 && len(stillLimited) == 0:
		headline = fmt.Sprintf("Rate Limit Lifted · %d Restored", len(recovered))
	case len(died) > 0 && len(limited) == 0 && len(recovered) == 0:
		headline = fmt.Sprintf("Nodes Down · %d Offline", len(died))
	case (len(limited) > 0 || len(stillLimited) > 0) && len(recovered) == 0:
		headline = fmt.Sprintf("Cooldown Active · %d Rate Limited", len(limited)+len(stillLimited))
	}

	headerText := strings.Join([]string{
		"-# Surfshark Pool · Node Monitor",
		"### " + headline,
		fmt.Sprintf("-# Ready **%d** / **%d** · Cooldown **%d** · Dead **%d**",
			summary.Healthy, summary.Total, summary.Cooldown, summary.Dead),
	}, "\n")

	lines := make([]string, 0, 3)
	if len(limited) > 0 || len(stillLimited) > 0 {
		combined := append(append([]nodeAlertEvent(nil), limited...), stillLimited...)
		names, maxCD := summarizeAlertGroup(combined, 4)
		label := "429 Cooldown"
		if len(stillLimited) > 0 && len(limited) == 0 {
			label = "Still Limited"
		}
		lines = append(lines, fmt.Sprintf("%s %s · Retry **%s**", label, names, maxCD))
	}
	if len(died) > 0 {
		names, maxCD := summarizeAlertGroup(died, 4)
		lines = append(lines, fmt.Sprintf("Dead %s · Recheck **%s**", names, maxCD))
	}
	if len(recovered) > 0 {
		names, _ := summarizeAlertGroup(recovered, 5)
		lines = append(lines, fmt.Sprintf("Restored %s · Probe **200 OK**", names))
	}
	if len(lines) < 3 {
		if nextIn := nextRecheckCountdown(entries); nextIn != "" {
			lines = append(lines, fmt.Sprintf("Next auto-check in **%s**", nextIn))
		}
	}
	if len(lines) == 0 {
		lines = append(lines, fmt.Sprintf("Pool **%d** ready · Skipping **%d** burned", summary.Healthy, summary.Cooldown+summary.Dead))
	}

	footer := "Burned and dead nodes are skipped · Rechecks run automatically on cooldown expiry"
	if summary.Healthy == 0 && summary.Total > 0 {
		footer = "All nodes are currently cooling down · Using soonest-expiring fallback until next check"
	}

	return map[string]any{
		"flags": discordComponentsV2Flag,
		"components": []map[string]any{
			{
				"type":         17,
				"accent_color": blushInvisibleAccent,
				"components": []map[string]any{
					{
						"type":    10,
						"content": headerText,
					},
					{
						"type":    14,
						"divider": true,
						"spacing": 2,
					},
					{
						"type":    10,
						"content": strings.Join(lines, "\n"),
					},
					{
						"type":    10,
						"content": "-# " + footer,
					},
				},
			},
		},
	}
}

func summarizeAlertGroup(events []nodeAlertEvent, limit int) (string, string) {
	names := make([]string, 0, min(len(events), limit))
	var longest time.Duration
	for i, ev := range events {
		if i < limit {
			names = append(names, "`"+ev.ProxyName+"`")
		}
		if ev.CooldownIn > longest {
			longest = ev.CooldownIn
		}
	}
	joined := strings.Join(names, ", ")
	if len(events) > limit {
		joined += fmt.Sprintf(" +**%d** more", len(events)-limit)
	}
	cdText := "soon"
	if longest > 0 {
		cdText = formatShortDuration(longest)
	}
	return joined, cdText
}

func nextRecheckCountdown(entries []proxyHealthEntry) string {
	now := time.Now()
	var soonest time.Time
	for _, e := range entries {
		if e.State == proxyStateHealthy || e.CooldownUntil.IsZero() {
			continue
		}
		if soonest.IsZero() || e.CooldownUntil.Before(soonest) {
			soonest = e.CooldownUntil
		}
	}
	if soonest.IsZero() {
		return ""
	}
	d := soonest.Sub(now)
	if d <= 0 {
		return "15s"
	}
	return formatShortDuration(d)
}

func formatShortDuration(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", max(1, int(d.Seconds())))
	}
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	s := int(d.Seconds()) % 60
	if h > 0 {
		if m > 0 {
			return fmt.Sprintf("%dh %dm", h, m)
		}
		return fmt.Sprintf("%dh", h)
	}
	if s > 0 && d < 5*time.Minute {
		return fmt.Sprintf("%dm %ds", m, s)
	}
	return fmt.Sprintf("%dm", m)
}
