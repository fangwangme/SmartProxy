package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/fangwangme/SmartProxy/internal/config"
	"github.com/fangwangme/SmartProxy/internal/version"
)

type options struct {
	command   string
	config    string
	debug     bool
	noRestore bool
	tailLines int
	follow    bool
}

// Run parses arguments and executes one command, returning the process exit
// code.
func Run(args []string, stdout, stderr io.Writer) int {
	root := projectRoot()
	opts, err := parseArgs(args, root)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	restoreMode := "normal"
	if opts.noRestore {
		restoreMode = "no-restore"
	}
	switch opts.command {
	case "serve":
		return serve(root, opts, restoreMode, stderr)
	case "start":
		return start(root, opts, restoreMode, stdout, stderr)
	case "stop":
		return stop(root, opts, stdout, stderr)
	case "restart":
		if code := stop(root, opts, stdout, stderr); code != 0 {
			return code
		}
		return start(root, opts, restoreMode, stdout, stderr)
	case "status":
		return status(root, opts, stdout, stderr)
	case "logs":
		return logs(root, opts, stdout, stderr)
	case "backup":
		return endpointCommand(root, opts, "backup-stats", stdout, stderr)
	case "reload":
		return endpointCommand(root, opts, "reload-sources", stdout, stderr)
	case "doctor":
		return doctor(root, opts, stdout, stderr)
	case "version":
		fmt.Fprintln(stdout, version.Display(config.IsTestVersion(root)))
		return 0
	case "help", "-h", "--help":
		printHelp(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "Unknown command: %s\nRun 'smartproxy help' for usage.\n", opts.command)
		return 2
	}
}

func parseArgs(args []string, root string) (options, error) {
	opts := options{command: "serve", tailLines: 20, config: filepath.Join(root, "config", "config.ini")}
	commandSet := false
	for index := 0; index < len(args); index++ {
		arg := args[index]
		switch {
		case arg == "--config":
			if index+1 >= len(args) {
				return opts, errors.New("--config requires a path")
			}
			index++
			opts.config = args[index]
		case strings.HasPrefix(arg, "--config="):
			opts.config = strings.TrimPrefix(arg, "--config=")
		case arg == "--debug":
			opts.debug = true
		case arg == "--no-restore":
			opts.noRestore = true
		case arg == "-f" || arg == "--follow":
			opts.follow = true
		case arg == "-n" || arg == "--lines":
			if index+1 >= len(args) {
				return opts, errors.New("-n requires a line count")
			}
			index++
			value, err := strconv.Atoi(args[index])
			if err != nil || value < 0 {
				return opts, errors.New("-n must be a non-negative integer")
			}
			opts.tailLines = value
		case arg == "-h" || arg == "--help":
			opts.command = "help"
		case strings.HasPrefix(arg, "-"):
			return opts, fmt.Errorf("unknown flag: %s", arg)
		default:
			if commandSet {
				return opts, fmt.Errorf("unexpected argument: %s", arg)
			}
			opts.command = arg
			commandSet = true
		}
	}
	if abs, err := filepath.Abs(opts.config); err == nil {
		opts.config = abs
	}
	return opts, nil
}

func projectRoot() string {
	if env := os.Getenv("SMARTPROXY_ROOT"); env != "" {
		if abs, err := filepath.Abs(env); err == nil {
			return abs
		}
	}
	executable, err := os.Executable()
	if err == nil {
		executable, _ = filepath.EvalSymlinks(executable)
		dir := filepath.Dir(executable)
		if filepath.Base(dir) == "bin" && filepath.Base(filepath.Dir(dir)) == ".local" {
			return filepath.Dir(filepath.Dir(dir))
		}
	}
	cwd, _ := os.Getwd()
	return cwd
}

func loadConfig(opts options, root string) (*config.Config, error) {
	return config.Load(opts.config, root)
}
