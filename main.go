package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	defaultListen      = "127.0.0.1:8317"
	defaultRefreshSkew = 10 * time.Minute
	defaultHTTPTimeout = 10 * time.Minute
	// defaultPromptKey is empty on purpose. prompt_cache_key scopes the
	// backend's cache routing affinity, so one constant shared by every client
	// and every conversation funnels unrelated transcripts into a single bucket
	// where they evict each other and only the common prefix stays hot. With no
	// key the backend hashes the prefix unscoped, which is strictly better than
	// a colliding one. Clients that send their own key, or a session id the
	// broker can derive one from, are unaffected either way.
	defaultPromptKey      = ""
	defaultUpstreamURL    = "https://chatgpt.com/backend-api/codex/responses"
	defaultModelsURL      = "https://chatgpt.com/backend-api/codex/models"
	defaultUsageURL       = "https://chatgpt.com/backend-api/wham/usage"
	defaultAlphaSearchURL = "https://chatgpt.com/backend-api/codex/alpha/search"
	// defaultModelsClientVersion is sent as the required ?client_version= query
	// param on the upstream codex/models endpoint. The upstream gates its model
	// list on this value (older versions return an empty list), so we send a recent
	// Codex CLI version to receive the full catalog.
	defaultModelsClientVersion = "0.162.1"
	// defaultUpstreamOriginator identifies the client to the Codex backend.
	// Some models (e.g. gpt-5.6-luna) are allowlisted to the official CLI's
	// originator and 404 for anything else, so we present as codex_cli_rs.
	defaultUpstreamOriginator = "codex_cli_rs"
	defaultInstructions       = "You are a helpful coding assistant."
	defaultRequestLogLimit    = 1000
	// defaultMaxConcurrent caps simultaneous upstream Codex calls (HTTP
	// dispatches and WebSocket sessions). 0 disables the cap.
	defaultMaxConcurrent = 8
)

var (
	version = "dev"
	commit  = ""
	date    = ""
)

type config struct {
	listen               string
	authFile             string
	authFiles            []string
	apiKey               string
	apiKeyFile           string
	keysFile             string
	promptCacheKey       string
	promptCacheRetention string
	refreshSkew          time.Duration
	upstreamURL          string
	modelsURL            string
	modelsClientVersion  string
	upstreamOriginator   string
	usageURL             string
	alphaSearchURL       string
	models               []string
	imageResponsesModel  string
	timeout              time.Duration
	shutdownTimeout      time.Duration
	requestLogLimit      int
	requestLogFile       string
	requestLogMaxBytes   int64
	maxConcurrent        int
	resetScheduler       bool
	resetStateFile       string
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)

	cmd := "serve"
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd = args[0]
		args = args[1:]
	}

	switch cmd {
	case "serve":
		if err := runServe(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return
			}
			log.Fatal(err)
		}
	case "doctor":
		if err := runDoctor(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return
			}
			log.Fatal(err)
		}
	case "version":
		fmt.Printf("codex-auth-broker %s commit=%s date=%s\n", valueOr(version, "dev"), valueOr(commit, "unknown"), valueOr(date, "unknown"))
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		usage(os.Stderr)
		os.Exit(2)
	}
}

func runServe(args []string) error {
	cfg, err := loadConfig(args)
	if err != nil {
		return err
	}
	pool := newAccountPool(cfg.authFiles, cfg.refreshSkew, &http.Client{
		Timeout: 30 * time.Second,
	})
	pricing, err := loadModelPricing()
	if err != nil {
		return err
	}
	requests := newRequestLogStore(cfg.requestLogLimit)
	requests.pricing = pricing
	if path := strings.TrimSpace(cfg.requestLogFile); path != "" && cfg.requestLogLimit > 0 {
		persist, err := openRequestLogFileWithLimit(path, cfg.requestLogMaxBytes)
		if err != nil {
			return err
		}
		defer persist.close()
		restored, maxID, err := persist.loadEntries(cfg.requestLogLimit)
		if err != nil {
			return fmt.Errorf("load persisted request log: %w", err)
		}
		requests.restore(restored, maxID)
		requests.persist = persist
		log.Printf("persisting request metadata (no prompts or tokens) to %s", persist.path)
	}
	keys, err := newKeyRegistry(cfg.apiKey, cfg.keysFile)
	if err != nil {
		return err
	}
	proxy := &responsesProxy{
		cfg:      cfg,
		pool:     pool,
		requests: requests,
		client: &http.Client{
			Timeout: cfg.timeout,
		},
		limiter: newConcurrencyLimiter(cfg.maxConcurrent, defaultQueueWait),
		keys:    keys,
	}
	if err := proxy.configureResetScheduler(); err != nil {
		return err
	}
	if proxy.resets != nil {
		defer proxy.resets.close()
	}

	mux := newServerMux(proxy)

	stop, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	go func() {
		<-stop.Done()
		stopSignals() // A second signal uses the operating system's default action.
	}()
	listener, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return err
	}
	log.Printf("codex-auth-broker listening on %s", listener.Addr())
	if len(cfg.authFiles) == 1 {
		log.Printf("using Codex auth file %s", cfg.authFiles[0])
	} else {
		labels := make([]string, 0, len(pool.accounts))
		for _, a := range pool.accounts {
			labels = append(labels, a.label)
		}
		log.Printf("using %d Codex accounts with failover: %s", len(cfg.authFiles), strings.Join(labels, ", "))
	}
	log.Printf("upstream responses endpoint %s", cfg.upstreamURL)
	log.Printf("dashboard available at http://%s/dashboard", cfg.listen)
	if !keys.enabled() {
		log.Printf("client API key disabled; bind to localhost or a private interface only")
	} else if strings.TrimSpace(cfg.keysFile) != "" {
		log.Printf("named client keys loaded from %s (%d entries; reloaded on change)", cfg.keysFile, len(keys.entries))
	}
	if cfg.maxConcurrent > 0 {
		log.Printf("upstream concurrency capped at %d (queue wait cap %s)", cfg.maxConcurrent, defaultQueueWait)
	} else {
		log.Printf("upstream concurrency unlimited")
	}
	if proxy.resets != nil {
		ctx, cancel := context.WithCancel(stop)
		done := make(chan struct{})
		go func() {
			defer close(done)
			proxy.resets.run(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
	}
	server := &http.Server{
		Addr:              cfg.listen,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}
	return serveHTTP(stop, server, listener, cfg.shutdownTimeout)
}

func (p *responsesProxy) configureResetScheduler() error {
	if !p.cfg.resetScheduler {
		return nil
	}
	m, err := newResetManager(p.cfg.resetStateFile, newResetUpstream(p, defaultResetCreditsURL))
	if errors.Is(err, errResetStateVersion) {
		log.Printf("reset scheduler disabled: %v", err)
		return nil
	}
	p.resets = m
	return err
}

func newServerMux(proxy *responsesProxy) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", proxy.handleDashboard)
	mux.HandleFunc("GET /dashboard", proxy.handleDashboard)
	mux.HandleFunc("GET /voice", proxy.handleVoice)
	mux.HandleFunc("POST /dashboard/api/logout", proxy.handleDashboardLogout)
	mux.HandleFunc("GET /dashboard/api/requests", proxy.handleDashboardRequests)
	mux.HandleFunc("DELETE /dashboard/api/requests", proxy.handleDashboardRequests)
	mux.HandleFunc("GET /dashboard/api/costs", proxy.handleDashboardCosts)
	mux.HandleFunc("GET /dashboard/api/usage/by-user", proxy.handleUsageByUser)
	mux.HandleFunc("GET /dashboard/api/usage", proxy.handleCodexUsage)
	mux.HandleFunc("GET /usage", proxy.handleCodexUsage)
	mux.HandleFunc("GET "+resetAPIPath, proxy.handleResets)
	mux.HandleFunc("POST "+resetAPIPath+"/schedules", proxy.handleResetMutation)
	mux.HandleFunc("POST "+resetAPIPath+"/schedules/{id}/cancel", proxy.handleResetMutation)
	mux.HandleFunc("POST "+resetAPIPath+"/schedules/{id}/reschedule", proxy.handleResetMutation)
	mux.HandleFunc("GET /healthz", proxy.handleHealth)
	mux.HandleFunc("GET /v1/models", proxy.withClientAuthentication(proxy.handleModels))
	mux.HandleFunc("GET /v1/usage", proxy.withClientAuthentication(proxy.handleUsageSummary))
	mux.HandleFunc("GET /v1/responses", proxy.withClientAuthentication(proxy.handleResponsesWebSocket))
	mux.HandleFunc("POST /v1/responses", proxy.withClientAuthentication(proxy.handleResponses))
	mux.HandleFunc("POST /v1/responses/compact", proxy.withClientAuthentication(proxy.handleCompact))
	mux.HandleFunc("GET /v1/capabilities", proxy.withClientAuthentication(proxy.handleCapabilities))
	mux.HandleFunc("POST /v1/realtime/calls", proxy.withClientAuthentication(proxy.handleLiveCall))
	mux.HandleFunc("POST /v1/live", proxy.withClientAuthentication(proxy.handleLiveCall))
	mux.HandleFunc("GET /v1/live/{call_id}", proxy.withClientAuthentication(proxy.handleLiveWebSocket))
	mux.HandleFunc("GET /v1/realtime", proxy.withClientAuthentication(proxy.handleLiveWebSocket))
	mux.HandleFunc("POST /v1/realtime/calls/{call_id}/hangup", proxy.withClientAuthentication(proxy.handleUnsupportedCapability))
	for _, path := range []string{"/v1/embeddings", "/v1/audio/transcriptions", "/v1/audio/translations", "/v1/audio/speech", "/v1/realtime/client_secrets", "/v1/realtime/sessions"} {
		mux.HandleFunc("POST "+path, proxy.withClientAuthentication(proxy.handleUnsupportedCapability))
	}
	mux.HandleFunc("POST /v1/images/generations", proxy.withClientAuthentication(proxy.handleImageGenerations))
	mux.HandleFunc("POST /v1/images/edits", proxy.withClientAuthentication(proxy.handleImageEdits))
	mux.HandleFunc("GET /v1/codex/responses", proxy.withClientAuthentication(proxy.handleResponsesWebSocket))
	mux.HandleFunc("POST /v1/codex/responses", proxy.withClientAuthentication(proxy.handleResponses))
	mux.HandleFunc("POST /v1/chat/completions", proxy.withClientAuthentication(proxy.handleChatCompletions))
	mux.HandleFunc("POST /v1/alpha/search", proxy.withClientAuthentication(proxy.handleAlphaSearch))
	return mux
}

func runDoctor(args []string) error {
	cfg, err := loadConfig(args)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 30 * time.Second}
	accounts := make([]map[string]any, 0, len(cfg.authFiles))
	overall := "ok"
	for _, file := range cfg.authFiles {
		auth := &authManager{authFile: file, refreshSkew: cfg.refreshSkew, client: client}
		entry := map[string]any{
			"auth_file":         file,
			"auth_file_warning": authFilePermissionWarning(file),
		}
		access, err := auth.current(context.Background())
		if err != nil {
			entry["status"] = "error"
			entry["error"] = err.Error()
			overall = "degraded"
		} else {
			entry["status"] = "ok"
			entry["account_id_present"] = access.AccountID != ""
			entry["access_token_present"] = access.AccessToken != ""
			entry["expires_at"] = access.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z07:00")
			entry["expires_in"] = access.ExpiresIn
			entry["refreshed_during_doctor"] = access.Refreshed
		}
		accounts = append(accounts, entry)
	}
	printDoctor(cfg, overall, accounts)
	return nil
}

func loadConfig(args []string) (config, error) {
	cfg := config{
		listen:               envOr("CODEX_AUTH_BROKER_LISTEN", defaultListen),
		authFile:             envOr("CODEX_AUTH_FILE", defaultAuthFile()),
		apiKey:               envOr("CODEX_AUTH_BROKER_API_KEY", ""),
		apiKeyFile:           envOr("CODEX_AUTH_BROKER_API_KEY_FILE", ""),
		keysFile:             envOr("CODEX_AUTH_BROKER_KEYS_FILE", ""),
		promptCacheKey:       envOr("CODEX_AUTH_BROKER_PROMPT_CACHE_KEY", defaultPromptKey),
		promptCacheRetention: envOr("CODEX_AUTH_BROKER_PROMPT_CACHE_RETENTION", ""),
		upstreamURL:          envOr("CODEX_AUTH_BROKER_UPSTREAM_RESPONSES_URL", defaultUpstreamURL),
		modelsURL:            envOr("CODEX_AUTH_BROKER_MODELS_URL", defaultModelsURL),
		modelsClientVersion:  envOr("CODEX_AUTH_BROKER_MODELS_CLIENT_VERSION", defaultModelsClientVersion),
		upstreamOriginator:   envOr("CODEX_AUTH_BROKER_UPSTREAM_ORIGINATOR", defaultUpstreamOriginator),
		usageURL:             envOr("CODEX_AUTH_BROKER_USAGE_URL", defaultUsageURL),
		alphaSearchURL:       envOr("CODEX_AUTH_BROKER_ALPHA_SEARCH_URL", defaultAlphaSearchURL),
		refreshSkew:          defaultRefreshSkew,
		models:               nil,
		imageResponsesModel:  envOr("CODEX_AUTH_BROKER_IMAGE_RESPONSES_MODEL", imageResponsesModel),
		timeout:              defaultHTTPTimeout,
		shutdownTimeout:      defaultShutdownTimeout,
		requestLogLimit:      defaultRequestLogLimit,
		requestLogFile:       defaultRequestLogFile(),
		requestLogMaxBytes:   defaultRequestLogMaxBytes,
		maxConcurrent:        defaultMaxConcurrent,
		resetScheduler:       os.Getenv("CODEX_AUTH_BROKER_RESET_SCHEDULER") == "1",
	}
	if value, present := os.LookupEnv("CODEX_AUTH_BROKER_REQUEST_LOG_FILE"); present {
		cfg.requestLogFile = strings.TrimSpace(value)
	}
	if value := strings.TrimSpace(os.Getenv("CODEX_AUTH_BROKER_REQUEST_LOG_MAX_BYTES")); value != "" {
		parsed, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return cfg, fmt.Errorf("invalid CODEX_AUTH_BROKER_REQUEST_LOG_MAX_BYTES: %w", err)
		}
		cfg.requestLogMaxBytes = parsed
	}
	if value := strings.TrimSpace(os.Getenv("CODEX_AUTH_BROKER_REFRESH_SKEW")); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			return cfg, fmt.Errorf("invalid CODEX_AUTH_BROKER_REFRESH_SKEW: %w", err)
		}
		cfg.refreshSkew = parsed
	}
	if value := strings.TrimSpace(os.Getenv("CODEX_AUTH_BROKER_MODELS")); value != "" {
		cfg.models = splitCSV(value)
	}
	if value := strings.TrimSpace(os.Getenv("CODEX_AUTH_BROKER_REQUEST_LOG_LIMIT")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return cfg, fmt.Errorf("invalid CODEX_AUTH_BROKER_REQUEST_LOG_LIMIT: %w", err)
		}
		cfg.requestLogLimit = parsed
	}
	if value := strings.TrimSpace(os.Getenv("CODEX_AUTH_BROKER_MAX_CONCURRENT")); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil {
			return cfg, fmt.Errorf("invalid CODEX_AUTH_BROKER_MAX_CONCURRENT: %w", err)
		}
		cfg.maxConcurrent = parsed
	}

	fs := flag.NewFlagSet("codex-auth-broker", flag.ContinueOnError)
	skewValue := cfg.refreshSkew.String()
	timeoutValue := cfg.timeout.String()
	shutdownValue := envOr("CODEX_AUTH_BROKER_SHUTDOWN_TIMEOUT", cfg.shutdownTimeout.String())
	modelsValue := strings.Join(cfg.models, ",")
	authFilesValue := envOr("CODEX_AUTH_FILES", "")
	fs.StringVar(&cfg.listen, "listen", cfg.listen, "listen address, for example 127.0.0.1:8317 or a Tailscale IP")
	fs.StringVar(&cfg.authFile, "auth-file", cfg.authFile, "Codex auth.json path (single account)")
	fs.StringVar(&authFilesValue, "auth-files", authFilesValue, "comma-separated Codex auth.json paths for multi-account failover (overrides --auth-file when set)")
	fs.StringVar(&cfg.apiKey, "api-key", cfg.apiKey, "optional client-facing bearer key")
	fs.StringVar(&cfg.apiKeyFile, "api-key-file", cfg.apiKeyFile, "optional file containing client-facing bearer key")
	fs.StringVar(&cfg.keysFile, "keys-file", cfg.keysFile, "JSON file of named client keys [{name,key,role,disabled}]; reloaded on change")
	fs.StringVar(&cfg.promptCacheKey, "prompt-cache-key", cfg.promptCacheKey, "prompt_cache_key to inject when absent; empty disables injection")
	fs.StringVar(&cfg.promptCacheRetention, "prompt-cache-retention", cfg.promptCacheRetention, "record legacy cache-retention intent (in_memory or 24h); never forwarded upstream")
	fs.StringVar(&cfg.upstreamURL, "upstream-responses-url", cfg.upstreamURL, "ChatGPT Codex Responses endpoint")
	fs.StringVar(&cfg.modelsURL, "models-url", cfg.modelsURL, "ChatGPT Codex models endpoint proxied by /v1/models")
	fs.StringVar(&cfg.usageURL, "usage-url", cfg.usageURL, "ChatGPT Codex usage endpoint")
	fs.StringVar(&cfg.alphaSearchURL, "alpha-search-url", cfg.alphaSearchURL, "ChatGPT Codex standalone search endpoint")
	fs.StringVar(&cfg.upstreamOriginator, "upstream-originator", cfg.upstreamOriginator, "originator header sent to Codex upstream; some models are gated to codex_cli_rs")
	fs.StringVar(&modelsValue, "models", modelsValue, "comma-separated model ids to serve statically from /v1/models; empty proxies the live Codex model list")
	fs.StringVar(&cfg.imageResponsesModel, "image-responses-model", cfg.imageResponsesModel, "Responses model used to invoke the image-generation tool")
	fs.StringVar(&skewValue, "refresh-skew", skewValue, "refresh access token when it expires within this duration")
	fs.StringVar(&timeoutValue, "timeout", timeoutValue, "upstream request timeout")
	fs.StringVar(&shutdownValue, "shutdown-timeout", shutdownValue, "time to drain requests and WebSocket sessions on shutdown; 0 cancels immediately")
	fs.IntVar(&cfg.requestLogLimit, "request-log-limit", cfg.requestLogLimit, "maximum in-memory dashboard request entries")
	fs.IntVar(&cfg.maxConcurrent, "max-concurrent", cfg.maxConcurrent, "maximum simultaneous upstream Codex calls; excess requests queue up to 120s then get 429; 0 disables the cap")
	fs.Int64Var(&cfg.requestLogMaxBytes, "request-log-max-bytes", cfg.requestLogMaxBytes, "maximum persisted request metadata bytes; 0 keeps unlimited history")
	fs.StringVar(&cfg.requestLogFile, "request-log-file", cfg.requestLogFile, "JSONL file for persistent request metadata; empty disables persistence")
	fs.BoolVar(&cfg.resetScheduler, "reset-scheduler", cfg.resetScheduler, "enable scheduling of Codex rate-limit resets")
	fs.StringVar(&cfg.resetStateFile, "reset-state-file", cfg.resetStateFile, "reset schedules JSON file (default: reset-schedules.json beside the first auth file)")
	fs.Usage = func() { usage(fs.Output()) }
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if fs.NArg() != 0 {
		return cfg, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	explicitAPIKey := false
	explicitAPIKeyFile := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "api-key":
			explicitAPIKey = true
		case "api-key-file":
			explicitAPIKeyFile = true
		}
	})
	if explicitAPIKey && explicitAPIKeyFile {
		return cfg, errors.New("api-key and api-key-file cannot both be set explicitly")
	}
	if explicitAPIKey {
		cfg.apiKeyFile = ""
	}
	if explicitAPIKeyFile {
		cfg.apiKey = ""
	}

	// Multi-account: --auth-files (or CODEX_AUTH_FILES) is a comma-separated pool
	// that overrides --auth-file. Falls back to the single --auth-file so existing
	// single-account setups keep working unchanged.
	files := splitCSV(authFilesValue)
	if len(files) == 0 {
		files = []string{cfg.authFile}
	}
	seen := map[string]os.FileInfo{}
	cfg.authFiles = make([]string, 0, len(files))
	for _, f := range files {
		ef, err := canonicalAuthPath(f)
		if err != nil {
			return cfg, err
		}
		stat, statErr := os.Stat(ef)
		if statErr != nil && !os.IsNotExist(statErr) {
			return cfg, statErr
		}
		for previousPath, previousStat := range seen {
			if ef == previousPath || (statErr == nil && previousStat != nil && os.SameFile(stat, previousStat)) {
				return cfg, fmt.Errorf("duplicate auth file %q", f)
			}
		}
		seen[ef] = stat
		cfg.authFiles = append(cfg.authFiles, ef)
	}
	cfg.authFile = cfg.authFiles[0]
	if cfg.resetStateFile == "" {
		cfg.resetStateFile = filepath.Join(filepath.Dir(cfg.authFile), "reset-schedules.json")
	} else {
		statePath, err := canonicalAuthPath(cfg.resetStateFile)
		if err != nil {
			return cfg, err
		}
		cfg.resetStateFile = statePath
	}
	if cfg.resetScheduler {
		if _, exists := seen[cfg.resetStateFile]; exists {
			return cfg, errors.New("reset-state-file must not be an auth file")
		}
	}
	if strings.TrimSpace(cfg.apiKey) == "" && strings.TrimSpace(cfg.apiKeyFile) != "" {
		secret, err := readSecretFile(cfg.apiKeyFile)
		if err != nil {
			return cfg, err
		}
		cfg.apiKey = secret
	}
	expandedKeys, err := expandPath(cfg.keysFile)
	if err != nil {
		return cfg, err
	}
	cfg.keysFile = expandedKeys
	// An empty model list is intentional: /v1/models then proxies the live
	// Codex model catalog instead of serving a static list.
	cfg.models = splitCSV(modelsValue)
	parsedSkew, err := time.ParseDuration(skewValue)
	if err != nil {
		return cfg, fmt.Errorf("invalid refresh-skew: %w", err)
	}
	cfg.refreshSkew = parsedSkew
	if cfg.refreshSkew < 0 {
		return cfg, errors.New("refresh-skew must be zero or greater")
	}
	parsedTimeout, err := time.ParseDuration(timeoutValue)
	if err != nil {
		return cfg, fmt.Errorf("invalid timeout: %w", err)
	}
	cfg.timeout = parsedTimeout
	if cfg.timeout < 0 {
		return cfg, errors.New("timeout must be zero or greater")
	}
	cfg.imageResponsesModel = strings.TrimSpace(cfg.imageResponsesModel)
	if cfg.imageResponsesModel == "" {
		return cfg, errors.New("image-responses-model must not be empty")
	}
	cfg.shutdownTimeout, err = time.ParseDuration(shutdownValue)
	if err != nil {
		return cfg, fmt.Errorf("invalid shutdown-timeout: %w", err)
	}
	if cfg.shutdownTimeout < 0 {
		return cfg, errors.New("shutdown-timeout must be zero or greater")
	}
	if retention := strings.TrimSpace(cfg.promptCacheRetention); retention != "" && retention != "in_memory" && retention != "24h" {
		return cfg, errors.New("prompt-cache-retention must be empty, in_memory, or 24h")
	}
	if cfg.requestLogMaxBytes < 0 {
		return cfg, errors.New("request-log-max-bytes must be zero or greater")
	}
	if cfg.requestLogLimit < 0 {
		return cfg, errors.New("request-log-limit must be zero or greater")
	}
	if cfg.maxConcurrent < 0 {
		return cfg, errors.New("max-concurrent must be zero (unlimited) or greater")
	}
	return cfg, nil
}

func usage(w interface{ Write([]byte) (int, error) }) {
	fmt.Fprint(w, `codex-auth-broker

Codex app-server powered auth bridge for Factory Droid and any client that
speaks the OpenAI Responses or Chat Completions API.

Factory Droid first:
  codex-auth-broker serve --listen 127.0.0.1:8317

Commands:
  serve     Run the OpenAI-compatible Responses and Chat Completions proxy
  doctor    Validate local Codex auth and print redacted status
  version   Print build metadata

Multi-account failover (pool several Codex accounts; rotate on 5h/weekly limits):
  codex-auth-broker serve --auth-files ~/.codex/auth.json,~/.codex-2/auth.json

Common flags:
  --listen                 Listen address
  --auth-file              Codex auth.json path (single account)
  --auth-files             Comma-separated auth.json paths for multi-account failover
  --api-key                Optional client-facing bearer key
  --api-key-file           Optional file containing client-facing bearer key
  --keys-file              JSON file of named client keys (name/key/role/disabled); reloaded on change
  --prompt-cache-key       Inject prompt_cache_key when clients omit it
  --prompt-cache-retention Record legacy retention intent; never forward it upstream
  --request-log-limit      In-memory dashboard request history size
  --shutdown-timeout       Drain requests and WebSocket sessions on shutdown (default 30s)
  --image-responses-model  Responses model that invokes image tools (default gpt-5.6-sol)
  --request-log-max-bytes   Maximum persisted log bytes; 0 disables the cap
  --request-log-file       JSONL file for persistent request metadata; empty disables
  --max-concurrent         Cap on simultaneous upstream Codex calls (default 8; 0 = unlimited)
  --reset-scheduler        Enable scheduling of Codex rate-limit resets (default off)
  --reset-state-file       Reset schedules JSON file (default: beside the first auth file)
`)
}

func splitCSV(value string) []string {
	var out []string
	for _, part := range strings.Split(value, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func valueOr(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}
