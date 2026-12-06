package cli

import (
	"fmt"
	"io"
)

func printHelp(writer io.Writer) {
	fmt.Fprint(writer, `SmartProxy - single-binary proxy pool service

Usage:
  smartproxy serve [--config PATH] [--debug] [--no-restore]
  smartproxy start|stop|restart|status|logs|backup|reload|doctor|version|help
  smartproxy config migrate [--config PATH] [--output PATH] [--force]

Commands:
  serve     Run in the foreground
  start     Detach, write the PID file, wait for the child to bind its listener
  stop      SIGTERM, wait for shutdown_deadline_seconds + 2, then SIGKILL
  restart   stop, then start
  status    PID, uptime, URL, log paths and /health summary
  logs      Tail the log; bare follows, -n N prints recent lines, -f follows
  backup    Trigger /backup-stats and print the summary
  reload    Trigger /reload-sources and print the summary
  doctor    Config, database/schema, dashboard build, backup and port checks
  config migrate
            Convert a legacy config/config.ini to config/config.toml
  version   Print the running version (with " (test)" in a worktree)
  help      This text

The default configuration is config/config.toml. INI files are not read by the
service; config migrate converts one offline. The database schema is installed
by running config/database_setup.sql. The file
is idempotent: on an existing database it applies added columns and indexes in
place. The binary never changes the schema; only a destructive release (marked
in the CHANGELOG) needs a drop and recreate.
`)
}
