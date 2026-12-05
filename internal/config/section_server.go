package config

import (
	"fmt"
	"time"
)

func (c *Config) loadServer(r *reader) error {
	port, err := r.intVal("server", "port", DefaultPort, 1, 65535)
	if err != nil {
		return err
	}
	c.Server.Port = port

	if _, err := r.intVal("server", "production_threads", DefaultProductionThreads, 1, 256); err != nil {
		return err
	}
	if _, ok := r.doc.Get("server", "production_threads"); ok {
		r.warn("[server] production_threads is deprecated and ignored; the Go service sizes itself.")
	}
	shutdown, err := r.floatVal("server", "shutdown_deadline_seconds", DefaultShutdownDeadlineSeconds, 1, 300)
	if err != nil {
		return err
	}
	c.Server.ShutdownDeadline = time.Duration(shutdown * float64(time.Second))
	if _, err := r.intVal("server", "background_workers", DefaultBackgroundWorkers, 1, 128); err != nil {
		return err
	}
	if _, ok := r.doc.Get("server", "background_workers"); ok {
		r.warn("[server] background_workers is deprecated and ignored; the Go scheduler sizes itself.")
	}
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
	retention, err := r.intVal("logging", "log_retention_days", DefaultLogRetentionDays, 1, 365)
	if err != nil {
		return err
	}
	c.Logging.RetentionDays = retention
	return nil
}

func (c *Config) loadDatabase(r *reader) error {
	c.Database.Host = r.str("database", "host", "localhost")
	port, err := r.intVal("database", "port", 5432, 1, 65535)
	if err != nil {
		return err
	}
	c.Database.Port = port
	c.Database.DBName = r.str("database", "dbname", DefaultDBName)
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
