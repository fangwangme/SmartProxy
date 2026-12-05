package config

import (
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
)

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
