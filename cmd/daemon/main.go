package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/waldman/anchor/config"
	"github.com/waldman/anchor/daemon"
	"github.com/waldman/anchor/fleet"
	"github.com/waldman/anchor/hostkey"
	"github.com/waldman/anchor/netinfo"
	"github.com/waldman/anchor/runner"
	anchors3 "github.com/waldman/anchor/s3"
	"github.com/waldman/anchor/state"
)

const defaultConfigPath = "/etc/anchor/anchor.toml"

// invocation is the parsed command line: the daemon (command "") or one of
// the commands of specs/14_members_forget.md.
type invocation struct {
	command     string // "", "members" or "forget"
	config      string
	daemon, dry bool
	long        bool     // members -l
	node        string   // members NODE, forget -node; empty for [daemon].node
	hosts       []string // forget HOSTs
}

// parseArgs parses args (without the program name). The command comes first,
// its flags after it; `anchor [-config PATH] [--daemon | --dry]` is unchanged.
func parseArgs(args []string) (invocation, error) {
	inv := invocation{}
	fs := flag.NewFlagSet("anchor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&inv.config, "config", defaultConfigPath, "path to config file")

	command := ""
	if len(args) > 0 && (args[0] == "members" || args[0] == "forget") {
		command, args = args[0], args[1:]
	}
	inv.command = command
	switch command {
	case "":
		fs.BoolVar(&inv.daemon, "daemon", false, "")
		fs.BoolVar(&inv.dry, "dry", false, "")
	case "members":
		fs.BoolVar(&inv.long, "l", false, "")
	case "forget":
		fs.StringVar(&inv.node, "node", "", "")
	}
	if err := fs.Parse(args); err != nil {
		return inv, err
	}
	rest := fs.Args()
	switch command {
	case "":
		if len(rest) > 0 {
			if rest[0] == "members" || rest[0] == "forget" {
				return inv, fmt.Errorf("%s must come first: anchor %s ...", rest[0], rest[0])
			}
			return inv, fmt.Errorf("unknown command %q", rest[0])
		}
		if inv.dry && inv.daemon {
			return inv, errors.New("--dry cannot be combined with --daemon")
		}
	case "members":
		if len(rest) > 1 {
			return inv, errors.New("members takes at most one NODE")
		}
		if len(rest) == 1 {
			inv.node = rest[0]
		}
	case "forget":
		if len(rest) == 0 {
			return inv, errors.New("forget needs at least one HOST")
		}
		inv.hosts = rest
	}
	return inv, nil
}

const usage = `usage: anchor [-config PATH] [--daemon | --dry]
       anchor members [-config PATH] [-l] [NODE]
       anchor forget  [-config PATH] [-node NODE] HOST [HOST...]`

func main() {
	inv, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "anchor: %v\n%s\n", err, usage)
		os.Exit(1)
	}

	cfg, err := config.Load(inv.config)
	if err != nil {
		fmt.Fprintf(os.Stderr, "anchor: %v\n", err)
		os.Exit(1)
	}

	if inv.command != "" {
		os.Exit(runCommand(cfg, inv))
	}
	dry, daemonMode := &inv.dry, &inv.daemon

	// In --dry mode stdout carries Ansible's diff, so logs go to stderr.
	logOut := os.Stdout
	if *dry {
		logOut = os.Stderr
	}
	setupLogging(cfg, logOut)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	awscfg, err := cfg.BuildAWSConfig(ctx)
	if err != nil {
		slog.Error("failed to build AWS config", "error", err)
		os.Exit(1)
	}

	if err := os.MkdirAll(cfg.Daemon.WorkingDir, 0755); err != nil {
		slog.Error("failed to create working directory", "error", err)
		os.Exit(1)
	}

	key, err := loadHostKey(cfg, *dry)
	if err != nil {
		slog.Error("host key", "path", hostkey.DefaultPath, "error", err)
		os.Exit(1)
	}
	keyPath, id, publicKey := "", "", ""
	if key != nil {
		keyPath, id, publicKey = hostkey.DefaultPath, key.ID(), key.PublicKey()
	}

	s3client := anchors3.New(awscfg, cfg)
	store := state.NewCompositeStore(awscfg, cfg, cfg.Daemon.WorkingDir)
	r := runner.New(cfg, keyPath, id)

	d, err := daemon.New(cfg, s3client, r, store, netinfo.NewInspector(), id, publicKey)
	if err != nil {
		slog.Error("failed to create daemon", "error", err)
		os.Exit(1)
	}

	if *dry {
		os.Exit(d.Dry(ctx, os.Stdout))
	}

	if *daemonMode {
		d.Run(ctx)
	} else {
		if err := d.RunOnce(ctx); err != nil {
			os.Exit(1)
		}
	}
}

// runCommand runs members or forget once (specs/14_members_forget.md).
func runCommand(cfg *config.Config, inv invocation) int {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	awscfg, err := cfg.BuildAWSConfig(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "anchor: AWS config: %v\n", err)
		return 1
	}
	api := dynamodb.NewFromConfig(awscfg)
	tables := fleet.Tables{State: cfg.State.DynamoDBTable, Facts: cfg.FactsTable()}
	node := inv.node
	if node == "" {
		node = cfg.Daemon.Node
	}

	if inv.command == "members" {
		err = fleet.Members(ctx, api, tables, node, inv.long, os.Stdout, os.Stderr)
	} else {
		err = fleet.Forget(ctx, api, tables, node, inv.hosts, os.Stdout)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "anchor: %v\n", err)
		return 1
	}
	return 0
}

// loadHostKey loads the host key, creating it when missing; --dry never
// creates one and runs without it. It logs one line either way
// (specs/12_host_key.md).
func loadHostKey(cfg *config.Config, dry bool) (*hostkey.Key, error) {
	if dry {
		key, err := hostkey.Load(hostkey.DefaultPath)
		if errors.Is(err, os.ErrNotExist) {
			slog.Info("host key", "path", hostkey.DefaultPath, "id", "none (--dry does not create one)", "facts_table", cfg.FactsTable())
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		slog.Info("host key", "path", hostkey.DefaultPath, "id", key.ID(), "created", false, "facts_table", cfg.FactsTable())
		return key, nil
	}
	key, created, err := hostkey.LoadOrCreate(hostkey.DefaultPath)
	if err != nil {
		return nil, err
	}
	slog.Info("host key", "path", hostkey.DefaultPath, "id", key.ID(), "created", created, "facts_table", cfg.FactsTable())
	return key, nil
}

func setupLogging(cfg *config.Config, out *os.File) {
	var level slog.Level
	switch cfg.Log.Level {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	var handler slog.Handler
	if cfg.Log.Format == "text" {
		handler = slog.NewTextHandler(out, opts)
	} else {
		handler = slog.NewJSONHandler(out, opts)
	}
	slog.SetDefault(slog.New(handler))
}
