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
	configSet bool
	output    string
	force     bool
	debug     bool
	noRestore bool
	tailLines int
	tailSet   bool
	follow    bool
	readyFD   int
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
	case "config-migrate":
		return migrateConfig(root, opts, stdout, stderr)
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
	opts := options{command: "help", tailLines: 20, config: config.DefaultPath(root)}
	commandSet := false
	for index := 0; index < len(args); index++ {
		arg := args[index]
		switch {
		case arg == "config" && index+1 < len(args) && args[index+1] == "migrate":
			if commandSet {
				return opts, fmt.Errorf("unexpected argument: %s", args[index+1])
			}
			opts.command = "config-migrate"
			commandSet = true
			index++
		case arg == "--config":
			if index+1 >= len(args) {
				return opts, errors.New("--config requires a path")
			}
			index++
			opts.config = args[index]
			opts.configSet = true
		case strings.HasPrefix(arg, "--config="):
			opts.config = strings.TrimPrefix(arg, "--config=")
			opts.configSet = true
		case arg == "--output":
			if index+1 >= len(args) {
				return opts, errors.New("--output requires a path")
			}
			index++
			opts.output = args[index]
		case strings.HasPrefix(arg, "--output="):
			opts.output = strings.TrimPrefix(arg, "--output=")
		case arg == "--force":
			opts.force = true
		case arg == "--debug":
			opts.debug = true
		case arg == "--no-restore":
			opts.noRestore = true
		case arg == "--ready-fd":
			if index+1 >= len(args) {
				return opts, errors.New("--ready-fd requires a descriptor")
			}
			index++
			value, err := strconv.Atoi(args[index])
			if err != nil || value < 3 {
				return opts, errors.New("--ready-fd must be a descriptor of at least 3")
			}
			opts.readyFD = value
		case strings.HasPrefix(arg, "--ready-fd="):
			value, err := strconv.Atoi(strings.TrimPrefix(arg, "--ready-fd="))
			if err != nil || value < 3 {
				return opts, errors.New("--ready-fd must be a descriptor of at least 3")
			}
			opts.readyFD = value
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
			opts.tailSet = true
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
	if !filepath.IsAbs(opts.config) {
		opts.config = filepath.Join(root, opts.config)
	}
	if abs, err := filepath.Abs(opts.config); err == nil {
		opts.config = abs
	}
	if opts.output != "" {
		if !filepath.IsAbs(opts.output) {
			opts.output = filepath.Join(root, opts.output)
		}
		if abs, err := filepath.Abs(opts.output); err == nil {
			opts.output = abs
		}
	}
	return opts, nil
}

func projectRoot() string {
	if env := os.Getenv("SMARTPROXY_ROOT"); env != "" {
		if abs, err := filepath.Abs(env); err == nil {
			return abs
		}
	}
	if executable, err := os.Executable(); err == nil {
		executable, _ = filepath.EvalSymlinks(executable)
		if root, ok := findRoot(filepath.Dir(executable)); ok {
			return root
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		if root, ok := findRoot(cwd); ok {
			return root
		}
		return cwd
	}
	return "."
}

// findRoot walks up from dir until it finds the checkout root. The binary can
// live at the repository root, under .local/bin, or in the caller's PATH, so
// neither the executable's directory nor the working directory alone is
// enough.
func findRoot(dir string) (string, bool) {
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if info, err := os.Stat(filepath.Join(dir, "config")); err == nil && info.IsDir() {
				return dir, true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func loadConfig(opts options, root string) (*config.Config, error) {
	return config.Load(opts.config, root)
}
