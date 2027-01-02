package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Container bootstrap. The image no longer ships a shell/entrypoint script:
// the binary itself prepares /data, writes a default config, drops root, and
// answers Docker's healthcheck.
const (
	containerEnv           = "OPENCODE2API_CONTAINER"
	containerDataDir       = "/data"
	containerExampleConfig = "/app/config.example.json"
	containerUID           = 65532
	containerGID           = 65532
)

// inContainer reports whether the image enabled container bootstrap.
func inContainer() bool { return envBool(containerEnv, false) }

// envString returns a trimmed environment value, or fallback when unset/blank.
func envString(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// envBool parses a boolean environment value, falling back on unset/invalid.
func envBool(key string, fallback bool) bool {
	v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(key)))
	if err != nil {
		return fallback
	}
	return v
}

// prepareContainer creates the config directory/file when missing, then
// best-effort chowns /data and drops to the distroless/scratch nonroot UID.
// It is a no-op when the process already runs unprivileged.
func prepareContainer(configPath string) error {
	if dir := filepath.Dir(configPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create config directory: %w%s", err, containerWriteHint(dir))
		}
	}

	createdConfig := false
	if _, err := os.Stat(configPath); errors.Is(err, fs.ErrNotExist) {
		// Check writability before reading the example: otherwise an
		// unwritable /data surfaces as "read example config: ...", which sends
		// the operator after the wrong problem. Missing config + unwritable
		// directory is unrecoverable, so this one is fatal.
		if err := requireContainerWritable(filepath.Dir(configPath)); err != nil {
			return err
		}
		if err := writeInitialConfig(configPath, containerExampleConfig); err != nil {
			return err
		}
		createdConfig = true
	} else if err != nil {
		return fmt.Errorf("stat config: %w", err)
	}

	// The config lives on a persistent volume, so a pool grown from a few
	// Surfshark profiles to 20+ later would otherwise keep using the stale
	// proxy list written on first boot. OPENCODE2API_SOCKS5_ADDR is the
	// deployment's source of truth: reconcile the socks5 fields in place on
	// every start while leaving every other admin-set field untouched.
	if !createdConfig {
		if err := syncSocks5ConfigFromEnv(configPath); err != nil {
			slog.Warn("failed to sync socks5 pool from env", "path", configPath, "error", err)
		}
	}

	if os.Geteuid() == 0 {
		chownTree(containerDataDir)
		if err := dropContainerPrivileges(); err != nil {
			return fmt.Errorf("drop privileges: %w", err)
		}
	}

	// Verify instead of trusting chownTree: it swallows errors by design
	// (read-only mounts, rootless/ID-mapped storage), and the privilege drop is
	// irreversible. Run this on the unprivileged path too — an existing config
	// with `--user` skips everything above, which is exactly the bind-mount case
	// that would otherwise keep running with no writable /data.
	//
	// Fatal when this run created the config: the probe above ran as root and
	// therefore always passed, so a chown that silently did nothing would leave
	// a root-owned config and a data dir the server UID cannot write — the
	// process would come up on the default password with nothing persisted.
	// A pre-existing config is different: the operator supplied it, and a
	// read-only mount is a legitimate deployment, so that only warns.
	if err := verifyContainerReadOnly(configPath); err != nil {
		if createdConfig {
			return err
		}
		slog.Warn(err.Error())
	}
	return nil
}

// directoryWritable probes for create permission in dir without leaving a file.
func directoryWritable(dir string) error {
	probe, err := os.CreateTemp(dir, ".write-probe-*")
	if err != nil {
		return err
	}
	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)
	return nil
}

// requireContainerWritable proves the current UID can create files next to the
// config, which is where stats.json, the log, and the models.dev cache also
// live. Failing here names the actual problem instead of surfacing a permission
// error much later from a log rotation or a config save.
func requireContainerWritable(dir string) error {
	if err := directoryWritable(dir); err != nil {
		return fmt.Errorf("container data directory %s is not writable by uid %d: %w%s",
			dir, os.Geteuid(), err, containerWriteHint(dir))
	}
	return nil
}

// verifyContainerReadOnly reports the degradation once at startup instead of
// letting it surface as scattered errors from a log rotation hours later. The
// caller decides whether that is fatal (freshly created config) or a warning
// (operator-supplied config on a read-only mount such as a Kubernetes
// ConfigMap).
func verifyContainerReadOnly(configPath string) error {
	dir := filepath.Dir(configPath)
	if err := directoryWritable(dir); err != nil {
		return fmt.Errorf("container data directory %s is not writable by uid %d; token stats, the log file, and the models.dev cache will not persist: %w%s",
			dir, os.Geteuid(), err, containerWriteHint(dir))
	}
	f, err := os.OpenFile(configPath, os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("config file %s is not writable by uid %d; admin panel edits and runtime config saves will not persist: %w",
			configPath, os.Geteuid(), err)
	}
	_ = f.Close()
	return nil
}

// containerHintBody is the single-line remedy text shared by the fatal error
// and the startup warning. It must fit one line: the warning emits it as a
// slog field, and a newline inside a value would be escaped into literal `\n`.
//
// The image has no shell, so a bare "permission denied" is undebuggable: the
// two causes (bind mount owned by the host user, read-only mount) need
// different remedies. A named volume is not affected: Docker seeds it from the
// image's /data, which is already owned by containerUID, so
// `--user 65532:65532` works there. A bind mount keeps the host owner and never
// gets chowned unless the process starts as root, which is exactly the case
// --user skips.
func containerHintBody(dir string) string {
	if os.Geteuid() == 0 {
		return fmt.Sprintf("running as root but %s is not writable — the mount is probably read-only "+
			"(check `:ro` / SELinux labels), or point OPENCODE2API_CONFIG at a writable path", dir)
	}
	return fmt.Sprintf("%s is not writable by uid %d. A bind mount keeps the host owner, so the "+
		"container user cannot create files there. Use a named volume instead of a bind mount, "+
		"pre-chown the host directory to %d:%d, or start without --user so the process begins as "+
		"root and can chown /data before dropping privileges", dir, os.Geteuid(), containerUID, containerGID)
}

// containerWriteHint is containerHintBody formatted for appending to a fatal
// bootstrap error, which is printed to stderr rather than logged.
func containerWriteHint(dir string) string {
	return "\nhint: " + containerHintBody(dir)
}

// writeInitialConfig copies the bundled example, or generates a SOCKS5-enabled
// config when OPENCODE2API_SOCKS5_ADDR is set. Existing files are never touched.
func writeInitialConfig(path, examplePath string) error {
	data, err := initialConfigBytes(examplePath)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write initial config: %w", err)
	}
	return nil
}

// syncSocks5ConfigFromEnv rewrites only the socks5_* fields in an existing
// config.json from OPENCODE2API_SOCKS5_ADDR / OPENCODE2API_SOCKS5_NAME. Other
// fields (password, aliases, key pool, admin edits) are preserved. No-op when
// the env var is unset or already matches, so a restart does not rewrite the
// file needlessly.
//
// An explicitly set but empty OPENCODE2API_SOCKS5_ADDR clears a pool persisted
// in config.json by an earlier deployment, letting the environment HTTP(S)
// proxy egress take over (deploy/crawlproxy sets it empty on purpose).
func syncSocks5ConfigFromEnv(path string) error {
	rawAddrs, present := os.LookupEnv("OPENCODE2API_SOCKS5_ADDR")
	addrs := parseSocks5Addrs(rawAddrs)
	if len(addrs) == 0 {
		if !present {
			return nil
		}
		return clearSocks5Config(path)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}
	if cfg == nil {
		cfg = map[string]any{}
	}

	baseName := envString("OPENCODE2API_SOCKS5_NAME", "proxy")
	proxies := make([]map[string]string, 0, len(addrs))
	for i, addr := range addrs {
		name := baseName
		if i > 0 {
			name = fmt.Sprintf("%s-%d", baseName, i+1)
		}
		proxies = append(proxies, map[string]string{
			"name":     name,
			"addr":     addr,
			"username": "",
			"password": "",
		})
	}
	active := addrs[0]
	if len(addrs) > 1 {
		active = socks5RR
	}

	changed := !jsonEqual(cfg["socks5_proxies"], proxies) ||
		cfg["active_socks5"] != active ||
		(len(addrs) > 1 && cfg["socks5_sticky"] != true)
	if !changed {
		return nil
	}
	cfg["socks5_proxies"] = proxies
	cfg["active_socks5"] = active
	if len(addrs) > 1 {
		cfg["socks5_sticky"] = true
	}

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	slog.Info("socks5 pool synced from env", "path", path, "exits", len(addrs), "active", active)
	return nil
}

// clearSocks5Config removes socks5_proxies and empties active_socks5 in an
// existing config.json so the gateway falls back to the environment HTTP(S)
// proxy (or direct). No-op when the config has no pool configured.
func clearSocks5Config(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}
	if cfg == nil {
		return nil
	}
	active, _ := cfg["active_socks5"].(string)
	proxies, _ := cfg["socks5_proxies"].([]any)
	if active == "" && len(proxies) == 0 {
		return nil
	}
	delete(cfg, "socks5_proxies")
	cfg["active_socks5"] = ""

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	slog.Info("socks5 pool cleared from env", "path", path)
	return nil
}

// jsonEqual compares two values by their canonical JSON encoding.
func jsonEqual(a, b any) bool {
	aa, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(aa) == string(bb)
}

// parseSocks5Addrs splits OPENCODE2API_SOCKS5_ADDR into unique non-empty
// addresses. Comma, whitespace and newline all separate entries so a multi-egress
// pool (one wireproxy SOCKS5 port per Surfshark WireGuard profile) can be seeded
// from a single env var.
func parseSocks5Addrs(raw string) []string {
	out := make([]string, 0, 4)
	seen := map[string]bool{}
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		addr := strings.TrimSpace(part)
		if addr == "" || seen[addr] {
			continue
		}
		seen[addr] = true
		out = append(out, addr)
	}
	return out
}

func initialConfigBytes(examplePath string) ([]byte, error) {
	addrs := parseSocks5Addrs(os.Getenv("OPENCODE2API_SOCKS5_ADDR"))
	if len(addrs) == 0 {
		data, err := os.ReadFile(examplePath)
		if err != nil {
			return nil, fmt.Errorf("read example config: %w", err)
		}
		return data, nil
	}

	baseName := envString("OPENCODE2API_SOCKS5_NAME", "proxy")
	proxies := make([]map[string]string, 0, len(addrs))
	for i, addr := range addrs {
		name := baseName
		if i > 0 {
			name = fmt.Sprintf("%s-%d", baseName, i+1)
		}
		proxies = append(proxies, map[string]string{
			"name":     name,
			"addr":     addr,
			"username": "",
			"password": "",
		})
	}
	active := addrs[0]
	if len(addrs) > 1 {
		// Multiple exits: round-robin with per-session sticky routing. On a
		// repeated 429 the gateway invalidates the session binding and the retry
		// lands on another Surfshark exit (the auto-reset behaviour).
		active = socks5RR
	}
	cfg := map[string]any{
		"model_alias": map[string]string{
			"deepseek-v4-flash": "deepseek-v4-flash-free",
			"mimo-v2.5":         "mimo-v2.5-free",
			"ling-3.0-flash":    "ling-3.0-flash-free",
			"nemotron-3-ultra":  "nemotron-3-ultra-free",
			"north-mini-code":   "north-mini-code-free",
			"laguna-s-2.1":      "laguna-s-2.1-free",
		},
		"reasoning_effort_map": map[string]string{
			"minimal": "low",
			"medium":  "medium",
			"high":    "high",
		},
		"force_disable_thinking": false,
		"socks5_proxies":         proxies,
		"active_socks5":          active,
	}
	if len(addrs) > 1 {
		cfg["socks5_sticky"] = true
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal initial config: %w", err)
	}
	return append(data, '\n'), nil
}

// chownTree mirrors the old `chown -R opencode2api:opencode2api /data` and
// intentionally ignores errors: bind mounts may be read-only or use IDs the
// container cannot change.
func chownTree(root string) {
	_ = filepath.WalkDir(root, func(path string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		_ = os.Lchown(path, containerUID, containerGID)
		return nil
	})
}

// probeHealth is used by `-healthcheck`, replacing the wget-based Docker
// healthcheck now that the image has no shell or busybox.
func probeHealth(port string) error {
	client := http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort("127.0.0.1", port) + "/health")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %s", resp.Status)
	}
	return nil
}
