package storage

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDSNKeepsAUnixSocketHost(t *testing.T) {
	options := Options{
		Host:     "/var/run/postgresql",
		Port:     5432,
		DBName:   "proxy_db",
		User:     "proxy_user",
		Password: "",
	}
	config, err := pgxpool.ParseConfig(options.DSN())
	if err != nil {
		t.Fatal(err)
	}
	if config.ConnConfig.Host != options.Host || config.ConnConfig.Port != 5432 {
		t.Fatalf("host/port = %q/%d", config.ConnConfig.Host, config.ConnConfig.Port)
	}
}

func TestDSNEscapesCredentialsAndIPv6(t *testing.T) {
	options := Options{
		Host:     "::1",
		Port:     5432,
		DBName:   "proxy_db",
		User:     "proxy_user",
		Password: "p@ss word:/?#",
	}
	config, err := pgxpool.ParseConfig(options.DSN())
	if err != nil {
		t.Fatal(err)
	}
	if config.ConnConfig.Host != "::1" || config.ConnConfig.Port != 5432 {
		t.Fatalf("host/port = %s/%d", config.ConnConfig.Host, config.ConnConfig.Port)
	}
	if config.ConnConfig.Database != "proxy_db" || config.ConnConfig.User != "proxy_user" {
		t.Fatalf("database/user = %s/%s", config.ConnConfig.Database, config.ConnConfig.User)
	}
	if config.ConnConfig.Password != "p@ss word:/?#" {
		t.Fatalf("password = %q", config.ConnConfig.Password)
	}
}
