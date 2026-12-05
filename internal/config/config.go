package config

import (
	"fmt"
	"math"
	"net"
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
	DefaultLogRetentionDays            = 3
	DefaultDBName                      = "proxy_db"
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
	Dir           string
	BaseName      string
	RetentionDays int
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
