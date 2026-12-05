package config

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Defaults are the values of config/config.example.ini. The example file is
// the deployment reference; these constants are what a missing key falls back
// to, and the drift check reports every key that only exists in the example.
const (
	DefaultPort                        = 6942
	DefaultProductionThreads           = 8
	DefaultShutdownDeadlineSeconds     = 20.0
	DefaultBackgroundWorkers           = 8
	DefaultConnectionLimit             = 1000
	DefaultReadinessMinUsablePool      = 1
	DefaultReadinessValidationMaxAge   = 2400.0
	DefaultReadinessFlushMaxAge        = 180.0
	DefaultLogDir                      = "./.local/logs"
	DefaultLogFileBaseName             = "proxy"
	DefaultDBMinConnections            = 2
	DefaultDBMaxConnections            = 50
	DefaultDBWriteMaxRetries           = 3
	DefaultDBWriteRetryBaseMS          = 25
	DefaultDBQueryTimeoutSeconds       = 15.0
	DefaultValidationTarget            = "https://httpbin.org/get"
	DefaultValidationWorkers           = 200
	DefaultValidationTimeoutSeconds    = 10.0
	DefaultValidationConnectTimeout    = 2.5
	DefaultValidationBatchLimit        = 2000
	DefaultValidationNewProxyRatio     = 0.5
	DefaultValidationSupplement        = 500
	DefaultValidationWindowMinutes     = 30
	DefaultMaxValidationsPerWindow     = 5
	DefaultFailedBackoffMaxHours       = 24.0
	DefaultValidationIntervalSeconds   = 120.0
	DefaultStatsFlushIntervalSeconds   = 60.0
	DefaultSourceRefreshIntervalSecond = 300.0
	DefaultFetchConnectTimeoutSeconds  = 30.0
	DefaultFetchTotalTimeoutSeconds    = 60.0
	DefaultFetchCurlRetries            = 2
	DefaultFetchCurlRetryDelaySeconds  = 1
	DefaultFetchBackoffBaseSeconds     = 30
	DefaultFetchBackoffMaxSeconds      = 1800
	DefaultFetchBackoffTransientMax    = 300
	DefaultMaxResponseBytes            = 20 << 20
	DefaultMaxPoolSize                 = 200
	DefaultStatsPoolMaxMultiplier      = 20
	DefaultCandidatePoolSize           = 300
	DefaultPoolRefreshSeconds          = 60.0
	DefaultExplorationSlots            = 30
	DefaultProxyInflightTimeoutSeconds = 120.0
	DefaultSelectionStrategy           = "softmax"
	DefaultSelectionWeightFloor        = 1.0
	DefaultSoftmaxTemperature          = 14.0
	DefaultTopTierSize                 = 100
	DefaultTopTierLoadPercentage       = 50
	DefaultPremiumPoolSize             = 20
	DefaultPremiumMinUsageCount        = 50
	DefaultReliabilityPrior            = 0.05
	DefaultReliabilitySlowAlpha        = 0.12
	DefaultReliabilityFastAlpha        = 0.30
	DefaultReliabilityDecayHalfLife    = 24.0
	DefaultReliabilityRecentLimit      = 100
	DefaultMaxFeedbackLatencyMS        = 24 * 60 * 60 * 1000
	DefaultOutageWindowSize            = 20
	DefaultOutageWindowMaxSize         = 200
	DefaultOutageMinDistinctProxies    = 10
	DefaultOutageFalsePositiveBudget   = 0.001
	DefaultOutageBaselineAlpha         = 0.2
	DefaultOutageHealthyRatio          = 0.5
	DefaultOutageFailureRatio          = 0.1
	DefaultOutageRecoveryRatio         = 0.3
	DefaultStatsBackupEnabled          = true
	DefaultStatsBackupIntervalSeconds  = 300.0
	DefaultStatsBackupPath             = "./.local/data/proxy_stats_backup.json"
	DefaultStatsRestoreMaxAgeHours     = 12.0
)

// PoolOverride is a [source_pool.<source>] section. Nil fields inherit the
// [source_pool] value.
type PoolOverride struct {
	CandidatePoolSize  *int
	ExplorationSlots   *int
	SoftmaxTemperature *float64
}

// FetcherJob is one [proxy_source_*] section.
type FetcherJob struct {
	Name            string
	URL             string
	Interval        time.Duration
	DefaultProtocol string
}

// ServerConfig is the [server] section.
type ServerConfig struct {
	Port                      int
	ProductionThreads         int
	ShutdownDeadline          time.Duration
	BackgroundWorkers         int
	ConnectionLimit           int
	ReadinessMinUsablePool    int
	ReadinessValidationMaxAge time.Duration
	ReadinessFlushMaxAge      time.Duration
	AllowedIPs                []net.IP
	TrustProxyHeaders         bool
	TrustedProxyIPs           []net.IP
	CORSAllowedOrigins        []string
}

// LoggingConfig is the [logging] section.
type LoggingConfig struct {
	Dir      string
	BaseName string
}

// DatabaseConfig is the [database] section.
type DatabaseConfig struct {
	Host            string
	Port            int
	DBName          string
	User            string
	Password        string
	MinConnections  int
	MaxConnections  int
	WriteMaxRetries int
	WriteRetryBase  time.Duration
	QueryTimeout    time.Duration
}

// DSN returns a libpq connection string.
func (d DatabaseConfig) DSN() string {
	return fmt.Sprintf("host=%s port=%d dbname=%s user=%s password=%s",
		d.Host, d.Port, d.DBName, d.User, d.Password)
}

// Target is the host/port/database triple the production guard compares.
type Target struct {
	Host   string
	Port   int
	DBName string
}

// Target returns the database target.
func (d DatabaseConfig) Target() Target {
	return Target{Host: d.Host, Port: d.Port, DBName: d.DBName}
}

// ValidatorConfig is the [validator] section.
type ValidatorConfig struct {
	Targets                 []string
	SuccessThreshold        int
	TargetMinSamples        int
	Timeout                 time.Duration
	ConnectTimeout          time.Duration
	TLSInsecureSkipVerify   bool
	Workers                 int
	BatchLimit              int
	NewProxyRatio           float64
	SupplementThreshold     int
	WindowMinutes           int
	MaxValidationsPerWindow int
	FailedBackoffMax        time.Duration
}

// SchedulerConfig is the [scheduler] section.
type SchedulerConfig struct {
	ValidationInterval time.Duration
	StatsFlushInterval time.Duration
	SourceRefresh      time.Duration
}

// FetcherConfig is the [fetcher] section.
type FetcherConfig struct {
	ConnectTimeout      time.Duration
	TotalTimeout        time.Duration
	Retries             int
	RetryDelay          time.Duration
	BackoffBase         time.Duration
	BackoffMax          time.Duration
	BackoffTransientMax time.Duration
	MaxResponseBytes    int64
}

// SourcesConfig is the [sources] section.
type SourcesConfig struct {
	Predefined    []string
	DefaultSource string
}

// SourcePoolConfig is the [source_pool] section.
type SourcePoolConfig struct {
	MaxPoolSize               int
	StatsPoolMaxMultiplier    int
	SelectionStrategy         string
	TopTierSize               int
	TopTierLoadPercentage     int
	CandidatePoolSize         int
	PoolRefresh               time.Duration
	ExplorationSlots          int
	ProxyInflightTimeout      time.Duration
	SelectionWeightFloor      float64
	SoftmaxTemperature        float64
	PremiumPoolSize           int
	PremiumMinUsageCount      int
	ReliabilityPrior          float64
	ReliabilitySlowAlpha      float64
	ReliabilityFastAlpha      float64
	ReliabilityDecayHalfLife  time.Duration
	ReliabilityRecentLimit    int
	MaxFeedbackLatencyMS      int64
	OutageGuardEnabled        bool
	OutageWindowSize          int
	OutageWindowMaxSize       int
	OutageMinDistinctProxies  int
	OutageFalsePositiveBudget float64
	OutageBaselineAlpha       float64
	OutageHealthyRatio        float64
	OutageFailureRatio        float64
	OutageRecoveryRatio       float64
	Overrides                 map[string]PoolOverride
}

// BackupConfig is the [backup] section.
type BackupConfig struct {
	Enabled       bool
	Interval      time.Duration
	Path          string
	RestoreMaxAge time.Duration
}

// Config is one fully validated configuration.
type Config struct {
	Path        string
	Root        string
	TestVersion bool
	Raw         *INI
	Server      ServerConfig
	Logging     LoggingConfig
	Database    DatabaseConfig
	Validator   ValidatorConfig
	Scheduler   SchedulerConfig
	Fetcher     FetcherConfig
	Sources     SourcesConfig
	SourcePool  SourcePoolConfig
	Backup      BackupConfig
	Jobs        []FetcherJob
	Warnings    []string
}

// Load reads, parses and validates a config file. Paths in the file resolve
// against root, which is also where config.example.ini is looked up.
func Load(path, root string) (*Config, error) {
	raw, err := LoadINI(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg := &Config{Path: path, Root: root, Raw: raw}
	cfg.TestVersion = IsTestVersion(root)
	r := &reader{ini: raw, warnings: &cfg.Warnings}

	if err := cfg.loadServer(r); err != nil {
		return nil, err
	}
	if err := cfg.loadLogging(r); err != nil {
		return nil, err
	}
	if err := cfg.loadDatabase(r); err != nil {
		return nil, err
	}
	if err := cfg.loadSources(r); err != nil {
		return nil, err
	}
	if err := cfg.loadSourcePool(r); err != nil {
		return nil, err
	}
	if err := cfg.loadValidator(r); err != nil {
		return nil, err
	}
	if err := cfg.loadScheduler(r); err != nil {
		return nil, err
	}
	if err := cfg.loadFetcher(r); err != nil {
		return nil, err
	}
	if err := cfg.loadBackup(r); err != nil {
		return nil, err
	}
	if err := cfg.loadJobs(r); err != nil {
		return nil, err
	}
	return cfg, nil
}

type reader struct {
	ini      *INI
	warnings *[]string
}

func (r *reader) warn(format string, args ...any) {
	*r.warnings = append(*r.warnings, fmt.Sprintf(format, args...))
}

func (r *reader) str(section, key, def string) string {
	if value, ok := r.ini.Get(section, key); ok {
		return value
	}
	return def
}

func (r *reader) intVal(section, key string, def, low, high int) (int, error) {
	raw := r.str(section, key, strconv.Itoa(def))
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("[%s] %s must be an integer: %q", section, key, raw)
	}
	if value < low || (high != 0 && value > high) {
		return 0, fmt.Errorf("[%s] %s is out of range: %d", section, key, value)
	}
	return value, nil
}

func (r *reader) floatVal(section, key string, def, low, high float64) (float64, error) {
	raw := r.str(section, key, strconv.FormatFloat(def, 'f', -1, 64))
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("[%s] %s must be a finite number: %q", section, key, raw)
	}
	if value < low || (high != 0 && value > high) {
		return 0, fmt.Errorf("[%s] %s is out of range: %g", section, key, value)
	}
	return value, nil
}

func (r *reader) boolVal(section, key string, def bool) (bool, error) {
	raw := r.str(section, key, strconv.FormatBool(def))
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("[%s] %s must be a boolean: %q", section, key, raw)
	}
}

func splitList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if value := strings.TrimSpace(part); value != "" {
			out = append(out, value)
		}
	}
	return out
}

func parseIPList(section, key string, values []string) ([]net.IP, error) {
	out := make([]net.IP, 0, len(values))
	for _, value := range values {
		ip := net.ParseIP(value)
		if ip == nil {
			return nil, fmt.Errorf("[%s] %s contains an invalid address: %q", section, key, value)
		}
		out = append(out, ip)
	}
	return out, nil
}

func (c *Config) loadServer(r *reader) error {
	port, err := r.intVal("server", "port", DefaultPort, 1, 65535)
	if err != nil {
		return err
	}
	c.Server.Port = port

	productionThreads, err := r.intVal("server", "production_threads", DefaultProductionThreads, 1, 256)
	if err != nil {
		return err
	}
	c.Server.ProductionThreads = productionThreads
	if _, ok := r.ini.Get("server", "production_threads"); ok {
		r.warn("[server] production_threads is deprecated and ignored; the Go service sizes itself.")
	}
	shutdown, err := r.floatVal("server", "shutdown_deadline_seconds", DefaultShutdownDeadlineSeconds, 1, 300)
	if err != nil {
		return err
	}
	c.Server.ShutdownDeadline = time.Duration(shutdown * float64(time.Second))
	workers, err := r.intVal("server", "background_workers", DefaultBackgroundWorkers, 1, 128)
	if err != nil {
		return err
	}
	c.Server.BackgroundWorkers = workers
	limit, err := r.intVal("server", "connection_limit", DefaultConnectionLimit, 1, 0)
	if err != nil {
		return err
	}
	c.Server.ConnectionLimit = limit
	minPool, err := r.intVal("server", "readiness_min_usable_pool", DefaultReadinessMinUsablePool, 0, 0)
	if err != nil {
		return err
	}
	c.Server.ReadinessMinUsablePool = minPool
	validationAge, err := r.floatVal("server", "readiness_validation_max_age_seconds", DefaultReadinessValidationMaxAge, 1, 0)
	if err != nil {
		return err
	}
	c.Server.ReadinessValidationMaxAge = time.Duration(validationAge * float64(time.Second))
	flushAge, err := r.floatVal("server", "readiness_flush_max_age_seconds", DefaultReadinessFlushMaxAge, 1, 0)
	if err != nil {
		return err
	}
	c.Server.ReadinessFlushMaxAge = time.Duration(flushAge * float64(time.Second))

	allowedRaw := r.str("server", "allowed_ips", "")
	if allowedRaw == "" {
		if legacy := r.str("server", "allowed_dashboard_ips", ""); legacy != "" {
			r.warn("[server] allowed_dashboard_ips is deprecated; use allowed_ips.")
			allowedRaw = legacy
		}
	}
	c.Server.AllowedIPs, err = parseIPList("server", "allowed_ips", splitList(allowedRaw))
	if err != nil {
		return err
	}
	c.Server.TrustProxyHeaders, err = r.boolVal("server", "trust_proxy_headers", false)
	if err != nil {
		return err
	}
	c.Server.TrustedProxyIPs, err = parseIPList("server", "trusted_proxy_ips", splitList(r.str("server", "trusted_proxy_ips", "")))
	if err != nil {
		return err
	}
	c.Server.CORSAllowedOrigins = splitList(r.str("server", "cors_allowed_origins", ""))
	return nil
}

func (c *Config) loadLogging(r *reader) error {
	c.Logging.Dir = r.str("logging", "log_dir", DefaultLogDir)
	c.Logging.BaseName = r.str("logging", "log_file_base_name", DefaultLogFileBaseName)
	if c.Logging.BaseName == "" {
		return fmt.Errorf("[logging] log_file_base_name must not be empty")
	}
	return nil
}

func (c *Config) loadDatabase(r *reader) error {
	c.Database.Host = r.str("database", "host", "localhost")
	port, err := r.intVal("database", "port", 5432, 1, 65535)
	if err != nil {
		return err
	}
	c.Database.Port = port
	c.Database.DBName = r.str("database", "dbname", "proxy_db")
	c.Database.User = r.str("database", "user", "proxy_user")
	c.Database.Password = r.str("database", "password", "")
	minConn, err := r.intVal("database", "min_connections", DefaultDBMinConnections, 1, 0)
	if err != nil {
		return err
	}
	maxConn, err := r.intVal("database", "max_connections", DefaultDBMaxConnections, 1, 0)
	if err != nil {
		return err
	}
	if minConn > maxConn {
		return fmt.Errorf("[database] min_connections must not exceed max_connections")
	}
	c.Database.MinConnections = minConn
	c.Database.MaxConnections = maxConn
	retries, err := r.intVal("database", "write_max_retries", DefaultDBWriteMaxRetries, 0, 20)
	if err != nil {
		return err
	}
	c.Database.WriteMaxRetries = retries
	baseMS, err := r.intVal("database", "write_retry_base_ms", DefaultDBWriteRetryBaseMS, 0, 60000)
	if err != nil {
		return err
	}
	c.Database.WriteRetryBase = time.Duration(baseMS) * time.Millisecond
	queryTimeout, err := r.floatVal("database", "query_timeout_seconds", DefaultDBQueryTimeoutSeconds, 0.001, 0)
	if err != nil {
		return err
	}
	c.Database.QueryTimeout = time.Duration(queryTimeout * float64(time.Second))
	return nil
}

func (c *Config) loadSources(r *reader) error {
	rawSources := splitList(r.str("sources", "predefined_sources", "default"))
	if len(rawSources) == 0 {
		return fmt.Errorf("[sources] predefined_sources must not be empty")
	}
	seenSources := map[string]bool{}
	for _, source := range rawSources {
		if len(source) > 50 {
			return fmt.Errorf("[sources] source names must be at most 50 characters")
		}
		if seenSources[source] {
			continue
		}
		seenSources[source] = true
		c.Sources.Predefined = append(c.Sources.Predefined, source)
	}
	defaultSource := strings.TrimSpace(r.str("sources", "default_source", "default"))
	if defaultSource == "" || len(defaultSource) > 50 {
		return fmt.Errorf("[sources] default_source must contain 1-50 characters")
	}
	c.Sources.DefaultSource = defaultSource
	found := false
	for _, source := range c.Sources.Predefined {
		if source == defaultSource {
			found = true
			break
		}
	}
	if !found {
		c.Sources.Predefined = append(c.Sources.Predefined, defaultSource)
	}
	return nil
}

func (c *Config) loadSourcePool(r *reader) error {
	var err error
	if c.SourcePool.MaxPoolSize, err = r.intVal("source_pool", "max_pool_size", DefaultMaxPoolSize, 1, 0); err != nil {
		return err
	}
	if c.SourcePool.StatsPoolMaxMultiplier, err = r.intVal("source_pool", "stats_pool_max_multiplier", DefaultStatsPoolMaxMultiplier, 1, 0); err != nil {
		return err
	}
	weighted, err := r.boolVal("source_pool", "weighted_selection_enabled", false)
	if err != nil {
		return err
	}
	if _, ok := r.ini.Get("source_pool", "weighted_selection_enabled"); ok {
		r.warn("[source_pool] weighted_selection_enabled is deprecated; use selection_strategy.")
	}
	strategy := strings.ToLower(strings.TrimSpace(r.str("source_pool", "selection_strategy", DefaultSelectionStrategy)))
	if weighted && strategy == "uniform" {
		strategy = "tiered"
	}
	switch strategy {
	case "uniform", "tiered", "weighted", "softmax":
	default:
		return fmt.Errorf("unknown selection_strategy: %q", strategy)
	}
	c.SourcePool.SelectionStrategy = strategy
	if c.SourcePool.TopTierSize, err = r.intVal("source_pool", "top_tier_size", DefaultTopTierSize, 0, 0); err != nil {
		return err
	}
	if c.SourcePool.TopTierSize > c.SourcePool.MaxPoolSize {
		return fmt.Errorf("[source_pool] top_tier_size must not exceed max_pool_size")
	}
	if c.SourcePool.TopTierLoadPercentage, err = r.intVal("source_pool", "top_tier_load_percentage", DefaultTopTierLoadPercentage, 0, 100); err != nil {
		return err
	}
	if c.SourcePool.CandidatePoolSize, err = r.intVal("source_pool", "candidate_pool_size", DefaultCandidatePoolSize, 1, 0); err != nil {
		return err
	}
	refresh, err := r.floatVal("source_pool", "pool_refresh_seconds", DefaultPoolRefreshSeconds, 0.001, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.SourcePool.PoolRefresh = time.Duration(refresh * float64(time.Second))
	if c.SourcePool.ExplorationSlots, err = r.intVal("source_pool", "exploration_slots", DefaultExplorationSlots, 0, 0); err != nil {
		return err
	}
	inflight, err := r.floatVal("source_pool", "proxy_inflight_timeout_seconds", DefaultProxyInflightTimeoutSeconds, 0.1, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.SourcePool.ProxyInflightTimeout = time.Duration(inflight * float64(time.Second))
	if c.SourcePool.SelectionWeightFloor, err = r.floatVal("source_pool", "selection_weight_floor", DefaultSelectionWeightFloor, 0.01, math.MaxFloat64); err != nil {
		return err
	}
	if c.SourcePool.SoftmaxTemperature, err = r.floatVal("source_pool", "softmax_temperature", DefaultSoftmaxTemperature, 0.1, math.MaxFloat64); err != nil {
		return err
	}
	if c.SourcePool.PremiumPoolSize, err = r.intVal("source_pool", "premium_pool_size", DefaultPremiumPoolSize, 0, 0); err != nil {
		return err
	}
	if c.SourcePool.PremiumMinUsageCount, err = r.intVal("source_pool", "premium_min_usage_count", DefaultPremiumMinUsageCount, 0, 0); err != nil {
		return err
	}
	if c.SourcePool.ReliabilityPrior, err = r.floatVal("source_pool", "reliability_prior", DefaultReliabilityPrior, 0, 1); err != nil {
		return err
	}
	if c.SourcePool.ReliabilitySlowAlpha, err = r.floatVal("source_pool", "reliability_slow_alpha", DefaultReliabilitySlowAlpha, 0.0001, 1); err != nil {
		return err
	}
	if c.SourcePool.ReliabilityFastAlpha, err = r.floatVal("source_pool", "reliability_fast_alpha", DefaultReliabilityFastAlpha, 0.0001, 1); err != nil {
		return err
	}
	if c.SourcePool.ReliabilityFastAlpha < c.SourcePool.ReliabilitySlowAlpha {
		return fmt.Errorf("[source_pool] reliability_fast_alpha must be >= reliability_slow_alpha")
	}
	halfLife, err := r.floatVal("source_pool", "reliability_decay_half_life_hours", DefaultReliabilityDecayHalfLife, 0.1, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.SourcePool.ReliabilityDecayHalfLife = time.Duration(halfLife * float64(time.Hour))
	if c.SourcePool.ReliabilityRecentLimit, err = r.intVal("source_pool", "reliability_recent_results_limit", DefaultReliabilityRecentLimit, 1, 0); err != nil {
		return err
	}
	latency, err := r.intVal("source_pool", "max_feedback_latency_ms", DefaultMaxFeedbackLatencyMS, 1, 0)
	if err != nil {
		return err
	}
	c.SourcePool.MaxFeedbackLatencyMS = int64(latency)
	if c.SourcePool.OutageGuardEnabled, err = r.boolVal("source_pool", "outage_guard_enabled", true); err != nil {
		return err
	}
	if c.SourcePool.OutageWindowSize, err = r.intVal("source_pool", "outage_window_size", DefaultOutageWindowSize, 1, 0); err != nil {
		return err
	}
	if c.SourcePool.OutageMinDistinctProxies, err = r.intVal("source_pool", "outage_min_distinct_proxies", DefaultOutageMinDistinctProxies, 1, c.SourcePool.OutageWindowSize); err != nil {
		return err
	}
	if c.SourcePool.OutageHealthyRatio, err = r.floatVal("source_pool", "outage_healthy_baseline_ratio", DefaultOutageHealthyRatio, 0, 1); err != nil {
		return err
	}
	if c.SourcePool.OutageFailureRatio, err = r.floatVal("source_pool", "outage_failure_baseline_ratio", DefaultOutageFailureRatio, 0, 1); err != nil {
		return err
	}
	if c.SourcePool.OutageRecoveryRatio, err = r.floatVal("source_pool", "outage_recovery_baseline_ratio", DefaultOutageRecoveryRatio, 0, 1); err != nil {
		return err
	}
	if !(c.SourcePool.OutageFailureRatio <= c.SourcePool.OutageRecoveryRatio && c.SourcePool.OutageRecoveryRatio <= c.SourcePool.OutageHealthyRatio) {
		return fmt.Errorf("[source_pool] outage ratios must satisfy failure <= recovery <= healthy")
	}
	if c.SourcePool.OutageBaselineAlpha, err = r.floatVal("source_pool", "outage_baseline_alpha", DefaultOutageBaselineAlpha, 0.001, 1); err != nil {
		return err
	}
	if c.SourcePool.OutageFalsePositiveBudget, err = r.floatVal("source_pool", "outage_false_positive_budget", DefaultOutageFalsePositiveBudget, 1e-9, 0.5); err != nil {
		return err
	}
	if c.SourcePool.OutageWindowMaxSize, err = r.intVal("source_pool", "outage_window_max_size", DefaultOutageWindowMaxSize, c.SourcePool.OutageWindowSize, 0); err != nil {
		return err
	}

	overrides, err := loadOverrides(r, c.Sources.Predefined)
	if err != nil {
		return err
	}
	c.SourcePool.Overrides = overrides
	return nil
}

func loadOverrides(r *reader, predefined []string) (map[string]PoolOverride, error) {
	known := map[string]bool{}
	for _, source := range predefined {
		known[source] = true
	}
	overrides := map[string]PoolOverride{}
	for _, section := range r.ini.Sections {
		if !strings.HasPrefix(section, "source_pool.") {
			continue
		}
		source := strings.TrimPrefix(section, "source_pool.")
		if !known[source] {
			return nil, fmt.Errorf("[%s] names a source that is not in [sources] predefined_sources", section)
		}
		override := PoolOverride{}
		for _, key := range r.ini.Options(section) {
			switch key {
			case "candidate_pool_size":
				value, err := r.intVal(section, key, 1, 1, 0)
				if err != nil {
					return nil, err
				}
				override.CandidatePoolSize = &value
			case "exploration_slots":
				value, err := r.intVal(section, key, 0, 0, 0)
				if err != nil {
					return nil, err
				}
				override.ExplorationSlots = &value
			case "softmax_temperature":
				value, err := r.floatVal(section, key, 0.1, 0.1, math.MaxFloat64)
				if err != nil {
					return nil, err
				}
				override.SoftmaxTemperature = &value
			default:
				return nil, fmt.Errorf("[%s] %s is not a per-source setting", section, key)
			}
		}
		overrides[source] = override
	}
	return overrides, nil
}

func (c *Config) loadValidator(r *reader) error {
	targets := splitList(r.str("validator", "validation_targets", ""))
	if len(targets) == 0 {
		targets = []string{strings.TrimSpace(r.str("validator", "validation_target", DefaultValidationTarget))}
	}
	seen := map[string]bool{}
	for _, target := range targets {
		if seen[target] {
			return fmt.Errorf("[validator] validation_targets must be independent and unique")
		}
		seen[target] = true
		parsed, err := url.Parse(target)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("[validator] validation targets must be absolute HTTP(S) URLs")
		}
	}
	c.Validator.Targets = targets
	var err error
	if c.Validator.SuccessThreshold, err = r.intVal("validator", "validation_success_threshold", len(targets), 1, 0); err != nil {
		return err
	}
	if c.Validator.SuccessThreshold > len(targets) {
		return fmt.Errorf("[validator] validation_success_threshold must not exceed validation target count")
	}
	if c.Validator.TargetMinSamples, err = r.intVal("validator", "validation_target_min_samples", 1, 1, 0); err != nil {
		return err
	}
	timeout, err := r.floatVal("validator", "validation_timeout_s", DefaultValidationTimeoutSeconds, 0.001, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.Validator.Timeout = time.Duration(timeout * float64(time.Second))
	connectTimeout, err := r.floatVal("validator", "validation_connect_timeout_s", DefaultValidationConnectTimeout, 0.001, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.Validator.ConnectTimeout = time.Duration(connectTimeout * float64(time.Second))
	if c.Validator.ConnectTimeout > c.Validator.Timeout {
		return fmt.Errorf("[validator] validation_connect_timeout_s must not exceed validation_timeout_s")
	}
	if c.Validator.TLSInsecureSkipVerify, err = r.boolVal("validator", "validation_tls_insecure_skip_verify", false); err != nil {
		return err
	}
	if c.Validator.Workers, err = r.intVal("validator", "validation_workers", DefaultValidationWorkers, 1, 10000); err != nil {
		return err
	}
	if c.Validator.BatchLimit, err = r.intVal("validator", "validation_batch_limit", DefaultValidationBatchLimit, 1, 0); err != nil {
		return err
	}
	if c.Validator.NewProxyRatio, err = r.floatVal("validator", "validation_new_proxy_ratio", DefaultValidationNewProxyRatio, 0, 1); err != nil {
		return err
	}
	if c.Validator.SupplementThreshold, err = r.intVal("validator", "validation_supplement_threshold", DefaultValidationSupplement, 0, 0); err != nil {
		return err
	}
	if c.Validator.SupplementThreshold > c.Validator.BatchLimit {
		return fmt.Errorf("[validator] validation_supplement_threshold must not exceed validation_batch_limit")
	}
	if c.Validator.WindowMinutes, err = r.intVal("validator", "validation_window_minutes", DefaultValidationWindowMinutes, 1, 0); err != nil {
		return err
	}
	if c.Validator.MaxValidationsPerWindow, err = r.intVal("validator", "max_validations_per_window", DefaultMaxValidationsPerWindow, 1, 0); err != nil {
		return err
	}
	if c.Validator.TargetMinSamples > c.Validator.BatchLimit {
		return fmt.Errorf("[validator] validation_target_min_samples must not exceed validation_batch_limit")
	}
	backoffHours, err := r.floatVal("validator", "failed_backoff_max_hours", DefaultFailedBackoffMaxHours, 0, 720)
	if err != nil {
		return err
	}
	c.Validator.FailedBackoffMax = time.Duration(backoffHours * float64(time.Hour))
	return nil
}

func (c *Config) loadScheduler(r *reader) error {
	validation, err := r.floatVal("scheduler", "validation_interval_seconds", DefaultValidationIntervalSeconds, 0.001, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.Scheduler.ValidationInterval = time.Duration(validation * float64(time.Second))
	flush, err := r.floatVal("scheduler", "stats_flush_interval_seconds", DefaultStatsFlushIntervalSeconds, 0.001, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.Scheduler.StatsFlushInterval = time.Duration(flush * float64(time.Second))
	refresh, err := r.floatVal("scheduler", "source_refresh_interval_seconds", DefaultSourceRefreshIntervalSecond, 0.001, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.Scheduler.SourceRefresh = time.Duration(refresh * float64(time.Second))
	return nil
}

func (c *Config) loadFetcher(r *reader) error {
	connect, err := r.floatVal("fetcher", "connect_timeout_s", DefaultFetchConnectTimeoutSeconds, 0.001, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.Fetcher.ConnectTimeout = time.Duration(connect * float64(time.Second))
	total, err := r.floatVal("fetcher", "total_timeout_s", DefaultFetchTotalTimeoutSeconds, 0.001, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.Fetcher.TotalTimeout = time.Duration(total * float64(time.Second))
	if c.Fetcher.ConnectTimeout > c.Fetcher.TotalTimeout {
		return fmt.Errorf("[fetcher] connect_timeout_s must not exceed total_timeout_s")
	}
	if c.Fetcher.Retries, err = r.intVal("fetcher", "curl_retries", DefaultFetchCurlRetries, 0, 0); err != nil {
		return err
	}
	if c.Fetcher.RetryDelay, err = durationSeconds(r, "fetcher", "curl_retry_delay_s", DefaultFetchCurlRetryDelaySeconds, 0); err != nil {
		return err
	}
	if c.Fetcher.BackoffBase, err = durationSeconds(r, "fetcher", "backoff_base_s", DefaultFetchBackoffBaseSeconds, 1); err != nil {
		return err
	}
	backoffMax, err := r.intVal("fetcher", "backoff_max_s", DefaultFetchBackoffMaxSeconds, int(c.Fetcher.BackoffBase/time.Second), 0)
	if err != nil {
		return fmt.Errorf("[fetcher] backoff_max_s must be at least backoff_base_s")
	}
	c.Fetcher.BackoffMax = time.Duration(backoffMax) * time.Second
	transient, err := r.intVal("fetcher", "backoff_transient_max_s", DefaultFetchBackoffTransientMax, int(c.Fetcher.BackoffBase/time.Second), int(c.Fetcher.BackoffMax/time.Second))
	if err != nil {
		return fmt.Errorf("[fetcher] backoff_transient_max_s must be between backoff_base_s and backoff_max_s")
	}
	c.Fetcher.BackoffTransientMax = time.Duration(transient) * time.Second
	maxBytes, err := r.intVal("fetcher", "max_response_bytes", DefaultMaxResponseBytes, 1, 0)
	if err != nil {
		return err
	}
	c.Fetcher.MaxResponseBytes = int64(maxBytes)
	return nil
}

func durationSeconds(r *reader, section, key string, def int, low int) (time.Duration, error) {
	value, err := r.intVal(section, key, def, low, 0)
	if err != nil {
		return 0, err
	}
	return time.Duration(value) * time.Second, nil
}

func (c *Config) loadBackup(r *reader) error {
	var err error
	if c.Backup.Enabled, err = r.boolVal("backup", "stats_backup_enabled", DefaultStatsBackupEnabled); err != nil {
		return err
	}
	interval, err := r.floatVal("backup", "stats_backup_interval_seconds", DefaultStatsBackupIntervalSeconds, 0.001, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.Backup.Interval = time.Duration(interval * float64(time.Second))
	path := r.str("backup", "stats_backup_path", DefaultStatsBackupPath)
	resolved, err := ResolvePath(c.Root, path)
	if err != nil {
		return err
	}
	c.Backup.Path = resolved
	age, err := r.floatVal("backup", "stats_restore_max_age_hours", DefaultStatsRestoreMaxAgeHours, 0, math.MaxFloat64)
	if err != nil {
		return err
	}
	c.Backup.RestoreMaxAge = time.Duration(age * float64(time.Hour))
	return nil
}

func (c *Config) loadJobs(r *reader) error {
	for _, section := range r.ini.Sections {
		if !strings.HasPrefix(section, "proxy_source_") {
			continue
		}
		url := strings.TrimSpace(r.str(section, "url", ""))
		if url == "" {
			continue
		}
		interval, err := r.floatVal(section, "update_interval_minutes", 60, 0.001, math.MaxFloat64)
		if err != nil {
			return err
		}
		c.Jobs = append(c.Jobs, FetcherJob{
			Name:            section,
			URL:             url,
			Interval:        time.Duration(interval * float64(time.Minute)),
			DefaultProtocol: strings.TrimSpace(r.str(section, "default_protocol", "")),
		})
	}
	return nil
}

// ResolvePath resolves a config path against the project root, expanding "~".
func ResolvePath(root, raw string) (string, error) {
	path := raw
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, path[2:])
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	return filepath.Abs(path)
}

// NoRestorePath returns the isolated sibling path written in --no-restore mode.
func NoRestorePath(path string) string {
	ext := filepath.Ext(path)
	if ext == "" {
		ext = ".json"
	}
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	return filepath.Join(filepath.Dir(path), base+".no-restore"+ext)
}

// IsTestVersion reports whether this checkout is a git worktree. That is the
// marker docs/specs/service-runtime.md section 12 defines, and it needs no
// config key.
func IsTestVersion(root string) bool {
	info, err := os.Lstat(filepath.Join(root, ".git"))
	return err == nil && info.Mode().IsRegular()
}

// MainCheckoutRoot resolves the checkout a worktree was branched from. It
// returns "" when root is not a worktree.
func MainCheckoutRoot(root string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, ".git"))
	if err != nil {
		return "", nil
	}
	line := strings.TrimSpace(string(data))
	if !strings.HasPrefix(line, "gitdir:") {
		return "", fmt.Errorf("unrecognised .git file in %s", root)
	}
	gitdir := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(root, gitdir)
	}
	gitdir = filepath.Clean(gitdir)
	// <main>/.git/worktrees/<name> -> <main>
	gitDir := filepath.Dir(filepath.Dir(gitdir))
	if filepath.Base(gitDir) != ".git" {
		return "", nil
	}
	return filepath.Dir(gitDir), nil
}

// ProductionTarget reads the main checkout's database target, if it exists.
func ProductionTarget(root string) (*Target, error) {
	mainRoot, err := MainCheckoutRoot(root)
	if err != nil || mainRoot == "" {
		return nil, err
	}
	path := filepath.Join(mainRoot, "config", "config.ini")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ini, err := ParseINI(data)
	if err != nil {
		return nil, fmt.Errorf("parse production config %s: %w", path, err)
	}
	host, _ := ini.Get("database", "host")
	portRaw, _ := ini.Get("database", "port")
	dbname, _ := ini.Get("database", "dbname")
	port := 5432
	if portRaw != "" {
		value, err := strconv.Atoi(strings.TrimSpace(portRaw))
		if err != nil {
			return nil, fmt.Errorf("parse production config %s: invalid database port", path)
		}
		port = value
	}
	if host == "" {
		host = "localhost"
	}
	return &Target{Host: host, Port: port, DBName: dbname}, nil
}

// CheckProductionTarget refuses a test run that points at the production
// database.
func (c *Config) CheckProductionTarget() error {
	if !c.TestVersion {
		return nil
	}
	production, err := ProductionTarget(c.Root)
	if err != nil {
		return fmt.Errorf("refusing to start: cannot resolve the main checkout's database target: %w", err)
	}
	if production == nil {
		return nil
	}
	mine := c.Database.Target()
	if sameTarget(mine, *production) {
		return fmt.Errorf("refusing to start: test database target %s:%d/%s matches the production config",
			mine.Host, mine.Port, mine.DBName)
	}
	return nil
}

func sameTarget(a, b Target) bool {
	return strings.EqualFold(a.Host, b.Host) && a.Port == b.Port && a.DBName == b.DBName
}

// Drift describes the differences between a live config and the example.
type Drift struct {
	Missing []string
	Unknown []string
	Checked bool
}

// CheckDrift compares the live file against the example. Proxy-source and
// per-source pool sections are per-deployment and are never diffed.
func (c *Config) CheckDrift(examplePath string) Drift {
	example, err := LoadINI(examplePath)
	if err != nil {
		return Drift{}
	}
	drift := Drift{Checked: true}
	isUserDefined := func(section string) bool {
		return strings.HasPrefix(section, "proxy_source_") || strings.HasPrefix(section, "source_pool.")
	}
	for _, section := range example.Sections {
		if isUserDefined(section) {
			continue
		}
		if !c.Raw.HasSection(section) {
			drift.Missing = append(drift.Missing, "["+section+"] (entire section)")
			continue
		}
		for _, key := range example.Options(section) {
			if _, ok := c.Raw.Get(section, key); !ok {
				drift.Missing = append(drift.Missing, "["+section+"] "+key)
			}
		}
	}
	for _, section := range c.Raw.Sections {
		if isUserDefined(section) || !example.HasSection(section) {
			continue
		}
		for _, key := range c.Raw.Options(section) {
			if _, ok := example.Get(section, key); !ok {
				drift.Unknown = append(drift.Unknown, "["+section+"] "+key)
			}
		}
	}
	return drift
}
