package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/mchurichi/peek/internal/config"
	"github.com/mchurichi/peek/internal/follow"
	"github.com/mchurichi/peek/internal/ingest"
	"github.com/mchurichi/peek/pkg/server"
	"github.com/mchurichi/peek/pkg/storage"
)

var version = "dev"

// Injectable so shutdown tests can exercise the same control flow on systems
// where signalling the current process is unsupported.
var notifyShutdownSignal = signal.Notify

func main() {
	// Check for subcommand first
	args := os.Args[1:]

	if len(args) > 0 {
		switch args[0] {
		case "version":
			printVersion()
			return
		case "help", "--help":
			printHelp()
			return
		case "db":
			if err := runDbCommand(args[1:]); err != nil {
				log.Fatalf("DB command error: %v", err)
			}
			return
		default:
			if !strings.HasPrefix(args[0], "-") {
				log.Fatalf("Unknown command: %s (use --help)", args[0])
			}
		}
	}

	// Define flags
	configPath := flag.String("config", "~/.peek/config.toml", "Path to config file")
	dbPath := flag.String("db-path", "", "Database path (overrides config)")
	retentionSize := flag.String("retention-size", "", "Max storage size (e.g., 1GB, 500MB)")
	retentionDays := flag.Int("retention-days", 0, "Max age of logs in days")
	format := flag.String("format", "auto", "Log format: auto, json, logfmt")
	port := flag.Int("port", 0, "HTTP server port")
	noBrowser := flag.Bool("no-browser", false, "Don't auto-open browser")
	all := flag.Bool("all", false, "Show all historic logs (collect mode only)")
	help := flag.Bool("help", false, "Show help")

	var paths []string
	flag.Func("follow", "Local file or glob (repeatable)", func(p string) error {
		if p == "" {
			return errors.New("empty follow path")
		}
		paths = append(paths, expandPath(p))
		return nil
	})
	fromStart := flag.Bool("from-start", false, "Read new file inputs from byte zero")
	noFollow := flag.Bool("no-follow", false, "Disable configured file inputs")
	flag.Parse()
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })

	if *help {
		printHelp()
		return
	}
	if err := validateNoPositionalArgs(flag.Args()); err != nil {
		log.Fatalf("%v (use --help)", err)
	}

	// Load configuration
	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// Override config with CLI flags
	if *dbPath != "" {
		cfg.Storage.DBPath = *dbPath
	}
	if *retentionSize != "" {
		cfg.Storage.RetentionSize = *retentionSize
	}
	if set["retention-days"] {
		cfg.Storage.RetentionDays = *retentionDays
	}
	if set["format"] {
		cfg.Parsing.Format = *format
	}
	if *port > 0 {
		cfg.Server.Port = *port
	}
	if *noBrowser {
		cfg.Server.AutoOpenBrowser = false
	}

	// Execute based on mode
	if *noFollow && len(paths) > 0 {
		log.Fatal("--no-follow conflicts with --follow")
	}
	if *noFollow {
		cfg.Follow.Paths = nil
	}
	if len(paths) > 0 {
		cfg.Follow.Paths = paths
	}
	if set["from-start"] {
		if len(cfg.Follow.Paths) == 0 {
			log.Fatal("--from-start requires file inputs")
		}
		cfg.Follow.FromStart = *fromStart
	}
	switch cfg.Parsing.Format {
	case "auto", "logfmt", "json":
	default:
		log.Fatal("invalid format")
	}
	if isStdinPiped() || len(cfg.Follow.Paths) > 0 {
		if err := runCollectMode(cfg, *all); err != nil {
			log.Fatalf("Collect mode error: %v", err)
		}
	} else {
		if err := runServerMode(cfg); err != nil {
			log.Fatalf("Server mode error: %v", err)
		}
	}
}

func printHelp() {
	fmt.Println(`Peek - Minimalist Log Collector & Viewer

USAGE:
    peek version                         Print build version
    cat app.log | peek [OPTIONS]         Collect logs from stdin (+ embedded web UI)
    peek [OPTIONS]                       Start web UI (browse previously collected logs)
    peek db stats                        Show database info
    peek --follow FILE [--follow GLOB]   Follow local files and browse history
    peek db reset-source --path FILE --force   Forget one checkpoint (keeps logs)
    peek db clean [OPTIONS]              Delete logs from database

COLLECT OPTIONS:
    --follow PATH          File or quoted glob (repeatable, replaces configured paths)
    --from-start           Start new inputs at byte zero (default EOF, checkpoints win)
    --no-follow            Ignore configured file inputs
    --all                  Show all historic logs alongside new ones (default: only current session)
    --config FILE          Path to config file (default: ~/.peek/config.toml)
    --db-path PATH         Database path (default: ~/.peek/segments)
    --retention-size SIZE  Storage size target (e.g., 1GB, 500MB)
    --retention-days DAYS  Max age of logs (e.g., 7, 30)
    --format FORMAT        auto | json | logfmt (default: auto)
    --port PORT            HTTP port for web UI (default: 8080)
    --no-browser           Don't auto-open browser

STANDALONE OPTIONS:
    --config FILE      Path to config file (default: ~/.peek/config.toml)
    --db-path PATH     Database path (default: ~/.peek/segments)
    --port PORT        HTTP port (default: 8080)
    --no-browser       Don't auto-open browser

DB CLEAN OPTIONS:
    --older-than DURATION  Delete logs older than duration (e.g., 24h, 7d, 2w)
    --level LEVEL          Delete only logs matching level (e.g., DEBUG)
    --force                Skip confirmation prompt

EXAMPLES:
    # Collect and view logs in real time (fresh mode - only current session)
    cat app.log | peek

    # Collect and view all historic logs alongside new ones
    cat app.log | peek --all

    # Collect from a running process with custom port
    kubectl logs my-pod -f | peek --port 8081

    # Browse previously collected logs
    peek

    # Show database info
    peek db stats

    # Delete all logs (with confirmation)
    peek db clean

    # Delete old logs without confirmation
    peek db clean --older-than 7d --force

    # Delete debug logs
    peek db clean --level DEBUG

For more information: https://github.com/mchurichi/peek`)
}

func printVersion() {
	fmt.Printf("peek %s\n", version)
}

func isStdinPiped() bool {
	stat, err := os.Stdin.Stat()
	return err == nil && (stat.Mode()&os.ModeCharDevice) == 0
}

func validateNoPositionalArgs(args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf("unknown argument(s): %s", strings.Join(args, " "))
}

func runDbCommand(args []string) error {
	if len(args) == 0 {
		fmt.Println("Usage: peek db [stats|clean|reset-source]")
		return fmt.Errorf("missing db subcommand")
	}

	subcommand := args[0]
	switch subcommand {
	case "reset-source":
		return resetSource(args[1:])
	case "stats":
		return runDbStats(args[1:])
	case "clean":
		return runDbClean(args[1:])
	default:
		return fmt.Errorf("unknown db subcommand: %s", subcommand)
	}
}

func runDbStats(args []string) error {
	fs := flag.NewFlagSet("db stats", flag.ExitOnError)
	configPath := fs.String("config", "~/.peek/config.toml", "Path to config file")
	dbPath := fs.String("db-path", "", "Database path (overrides config)")
	fs.Parse(args)

	// Load configuration
	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	// Override config with CLI flags
	if *dbPath != "" {
		cfg.Storage.DBPath = *dbPath
	}

	// Initialize storage
	storageCfg := storage.Config{
		DBPath:        expandPath(cfg.Storage.DBPath),
		RetentionSize: cfg.GetRetentionSizeBytes(),
		RetentionDays: cfg.Storage.RetentionDays,
	}

	db, err := storage.Open(storageCfg)
	if err != nil {
		return fmt.Errorf("failed to initialize storage: %w", err)
	}
	defer db.Close()

	// Get stats
	stats, err := db.GetStats()
	if err != nil {
		return fmt.Errorf("failed to get stats: %w", err)
	}

	oldest, newest, err := db.GetOldestNewest()
	if err != nil {
		return fmt.Errorf("failed to get oldest/newest: %w", err)
	}

	// Print stats
	fmt.Println("Database Statistics")
	fmt.Println("===================")
	fmt.Printf("Path:          %s\n", db.GetDBPath())
	fmt.Printf("Total logs:    %d\n", stats.TotalLogs)
	fmt.Printf("Database size: %.2f MB\n", stats.DBSizeMB)
	if !oldest.IsZero() {
		fmt.Printf("Oldest entry:  %s\n", oldest.Format(time.RFC3339))
	}
	if !newest.IsZero() {
		fmt.Printf("Newest entry:  %s\n", newest.Format(time.RFC3339))
	}
	if len(stats.Levels) > 0 {
		fmt.Println("\nLogs by level:")
		for level, count := range stats.Levels {
			fmt.Printf("  %s: %d\n", level, count)
		}
	}

	return nil
}

func runDbClean(args []string) error {
	fs := flag.NewFlagSet("db clean", flag.ExitOnError)
	configPath := fs.String("config", "~/.peek/config.toml", "Path to config file")
	dbPath := fs.String("db-path", "", "Database path (overrides config)")
	olderThan := fs.String("older-than", "", "Delete logs older than duration (e.g., 24h, 7d, 2w)")
	level := fs.String("level", "", "Delete only logs matching level (e.g., DEBUG)")
	force := fs.Bool("force", false, "Skip confirmation prompt")
	fs.Parse(args)

	// Load configuration
	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	// Override config with CLI flags
	if *dbPath != "" {
		cfg.Storage.DBPath = *dbPath
	}

	// Initialize storage
	storageCfg := storage.Config{
		DBPath:        expandPath(cfg.Storage.DBPath),
		RetentionSize: cfg.GetRetentionSizeBytes(),
		RetentionDays: cfg.Storage.RetentionDays,
	}

	db, err := storage.Open(storageCfg)
	if err != nil {
		return fmt.Errorf("failed to initialize storage: %w", err)
	}
	defer db.Close()

	// Get stats before deletion
	stats, err := db.GetStats()
	if err != nil {
		return fmt.Errorf("failed to get stats: %w", err)
	}

	var deleteCount int
	var confirmMsg string

	if *level != "" {
		// Count entries to delete
		if count, ok := stats.Levels[*level]; ok {
			deleteCount = count
			estimatedSize := 0.0
			if stats.TotalLogs > 0 {
				estimatedSize = stats.DBSizeMB * (float64(count) / float64(stats.TotalLogs))
			}
			confirmMsg = fmt.Sprintf("This will delete %d log entries with level %s (%.2f MB estimated) and then attempt to reclaim disk space. Continue?", count, *level, estimatedSize)
		} else {
			fmt.Printf("No logs found with level %s\n", *level)
			return nil
		}
	} else if *olderThan != "" {
		// Parse duration
		duration, err := parseDuration(*olderThan)
		if err != nil {
			return fmt.Errorf("invalid duration: %w", err)
		}
		confirmMsg = fmt.Sprintf("This will delete logs older than %s and then attempt to reclaim disk space. Continue?", duration)
	} else {
		// Delete all
		deleteCount = stats.TotalLogs
		confirmMsg = fmt.Sprintf("This will delete all %d log entries (%.2f MB) and then reclaim disk space. Continue?", deleteCount, stats.DBSizeMB)
	}

	// Confirm deletion
	if !*force {
		fmt.Printf("⚠️  %s [y/N] ", confirmMsg)
		var response string
		fmt.Scanln(&response)
		if strings.ToLower(response) != "y" && strings.ToLower(response) != "yes" {
			fmt.Println("Aborted.")
			return nil
		}
	}

	// Perform deletion
	var deleted int
	if *level != "" {
		deleted, err = db.DeleteByLevel(*level)
		if err != nil {
			return fmt.Errorf("failed to delete by level: %w", err)
		}
	} else if *olderThan != "" {
		duration, _ := parseDuration(*olderThan)
		cutoff := time.Now().Add(-duration)

		deleted, err = db.DeleteOlderThan(cutoff)
		if err != nil {
			return fmt.Errorf("failed to delete older entries: %w", err)
		}
	} else {
		deleted, err = db.DeleteAll()
		if err != nil {
			return fmt.Errorf("failed to delete all: %w", err)
		}
	}

	fmt.Println("File checkpoints preserved.")
	fmt.Printf("Deleted %d entries.\n", deleted)

	// Compact database until there is no more reclaimable value-log data.
	compaction, err := db.CompactDatabaseFully()
	if err != nil {
		log.Printf("Warning: Failed to fully compact database: %v", err)
	}

	beforeMB := float64(compaction.BeforeBytes) / (1024 * 1024)
	afterMB := float64(compaction.AfterBytes) / (1024 * 1024)
	reclaimedMB := float64(compaction.ReclaimedBytes) / (1024 * 1024)
	passWord := "passes"
	if compaction.Passes == 1 {
		passWord = "pass"
	}

	if err != nil {
		fmt.Printf("Compaction stopped early after %d GC %s (current size %.2f MB).\n", compaction.Passes, passWord, afterMB)
		return nil
	}

	if compaction.Passes == 0 {
		fmt.Printf("No additional disk space reclaimable right now (size %.2f MB).\n", afterMB)
		return nil
	}

	if compaction.ReclaimedBytes > 0 {
		fmt.Printf("Reclaimed %.2f MB in %d GC %s (%.2f MB -> %.2f MB).\n", reclaimedMB, compaction.Passes, passWord, beforeMB, afterMB)
		return nil
	}

	fmt.Printf("Compaction ran %d GC %s; size unchanged at %.2f MB.\n", compaction.Passes, passWord, afterMB)
	return nil
}

func parseDuration(s string) (time.Duration, error) {
	// Support Go durations (24h) and shorthand (7d, 2w)
	if strings.HasSuffix(s, "d") {
		days, err := time.ParseDuration(strings.TrimSuffix(s, "d") + "h")
		if err != nil {
			return 0, err
		}
		return days * 24, nil
	}
	if strings.HasSuffix(s, "w") {
		weeks, err := time.ParseDuration(strings.TrimSuffix(s, "w") + "h")
		if err != nil {
			return 0, err
		}
		return weeks * 24 * 7, nil
	}
	return time.ParseDuration(s)
}

func resetSource(args []string) error {
	fs := flag.NewFlagSet("db reset-source", flag.ContinueOnError)
	cfgPath := fs.String("config", "~/.peek/config.toml", "Configuration")
	path := fs.String("path", "", "Exact primary file path")
	dbPath := fs.String("db-path", "", "Database path")
	force := fs.Bool("force", false, "Confirm reset, preserving stored logs")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*force || *path == "" || fs.NArg() != 0 {
		return errors.New("use db reset-source --path FILE --force to forget one checkpoint (re-import can duplicate logs)")
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *dbPath != "" {
		cfg.Storage.DBPath = *dbPath
	}
	abs, err := filepath.Abs(expandPath(*path))
	if err != nil {
		return err
	}
	db, err := storage.Open(storage.Config{DBPath: expandPath(cfg.Storage.DBPath)})
	if err != nil {
		return err
	}
	defer db.Close()
	if err = db.ResetSource(abs); err != nil {
		return err
	}
	fmt.Println("Checkpoint removed. Existing logs preserved. Use --from-start on next follow to re-import.")
	return nil
}

func runCollectMode(cfg *config.Config, showAll bool) error {
	return run(cfg, isStdinPiped(), showAll || len(cfg.Follow.Paths) > 0)
}

func runServerMode(cfg *config.Config) error { return run(cfg, false, true) }

func run(cfg *config.Config, stdin, showAll bool) (result error) {
	shutdownSignals := make(chan os.Signal, 1)
	notifyShutdownSignal(shutdownSignals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(shutdownSignals)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db, err := storage.Open(storage.Config{
		DBPath: expandPath(cfg.Storage.DBPath), RetentionSize: cfg.GetRetentionSizeBytes(), RetentionDays: cfg.Storage.RetentionDays,
	})
	if err != nil {
		return fmt.Errorf("initialize storage: %w", err)
	}
	defer func() { result = errors.Join(result, db.Sync(), db.Close()) }()

	var startTime *time.Time
	if !showAll {
		_, newest, err := db.GetOldestNewest()
		if err != nil {
			return err
		}
		if !newest.IsZero() {
			baseline := newest.Add(time.Nanosecond)
			startTime = &baseline
		}
	}
	srv := server.NewServer(db, startTime)
	pipe := ingest.New(db, cfg.Parsing.Format, srv.BroadcastLog)
	var manager *follow.Manager
	if len(cfg.Follow.Paths) > 0 {
		manager, err = follow.New(pipe, cfg.Follow.Paths, cfg.Follow.FromStart, db.GetDBPath())
		if err != nil {
			return err
		}
		manager.CatchUpGuard = srv.TryBeginCatchUp
		srv.Sources = manager.Status
	}
	listener, err := srv.Listen(cfg.Server.Port)
	if err != nil {
		return err
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(listener) }()
	if cfg.Server.AutoOpenBrowser {
		go openBrowser(fmt.Sprintf("http://localhost:%d", cfg.Server.Port))
	}
	var finished chan struct{}
	if manager != nil {
		finished = make(chan struct{})
		go func() { defer close(finished); manager.Run(ctx) }()
	}
	var lines <-chan input
	if stdin {
		lines = scanInput(ctx, os.Stdin)
	}
loop:
	for {
		select {
		case <-shutdownSignals:
			break loop
		case result = <-serveErr:
			break loop
		case item, ok := <-lines:
			if !ok {
				lines = nil
				log.Print("Stdin complete. Server still running.")
				continue
			}
			if item.err != nil {
				if manager == nil {
					result = item.err
					break loop
				}
				log.Printf("stdin: %v", item.err)
				continue
			}
			if item.line == "" {
				item.acknowledge(ctx)
				continue
			}
			e, err := pipe.Parse(item.line)
			if err != nil {
				log.Printf("Skipping invalid stdin line: %v", err)
				item.acknowledge(ctx)
				continue
			}
			// Do not consume another line until this parsed record has a
			// durable outcome. Pressure is known before the append; ambiguous
			// or terminal failures must stop the command, not discard input.
			stop, err := commitStdinRecord(func() error {
				return pipe.Commit("", nil, nil, []*storage.LogEntry{e})
			}, shutdownSignals, serveErr, 500*time.Millisecond)
			if stop {
				result = err
				break loop
			}
			item.acknowledge(ctx)
		}
	}
	cancel()
	if finished != nil {
		<-finished
	}
	shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	srv.Shutdown(shutdown)
	return result
}

// commitStdinRecord retries only pressure refusals known to have happened
// before writing. The caller retains exactly one parsed record during retries;
// the unbuffered input channel propagates backpressure to the scanner and pipe.
// A terminal or ambiguous error must be reported without retrying it blindly.
func commitStdinRecord(commit func() error, shutdown <-chan os.Signal, serverError <-chan error, retry time.Duration) (bool, error) {
	err := commit()
	if errors.Is(err, storage.ErrSegmentSpacePressure) {
		log.Printf("Stdin storage paused: %v; retaining input and retrying", err)
	}
	for errors.Is(err, storage.ErrSegmentSpacePressure) {
		timer := time.NewTimer(retry)
		select {
		case <-shutdown:
			timer.Stop()
			return true, fmt.Errorf("stdin stopped with an uncommitted record: %w", err)
		case serveErr := <-serverError:
			timer.Stop()
			return true, errors.Join(serveErr, fmt.Errorf("stdin stopped with an uncommitted record: %w", err))
		case <-timer.C:
			// If the delay and shutdown both became ready, prefer shutdown
			// to starting another transaction after a stop request.
			select {
			case <-shutdown:
				return true, fmt.Errorf("stdin stopped with an uncommitted record: %w", err)
			case serveErr := <-serverError:
				return true, errors.Join(serveErr, fmt.Errorf("stdin stopped with an uncommitted record: %w", err))
			default:
			}
			err = commit()
		}
	}
	if err != nil {
		return true, fmt.Errorf("stdin store failed (record not acknowledged): %w", err)
	}
	return false, nil
}

type input struct {
	line string
	err  error
	ack  chan<- struct{}
}

func (i input) acknowledge(ctx context.Context) {
	if i.ack == nil {
		return
	}
	select {
	case i.ack <- struct{}{}:
	case <-ctx.Done():
	}
}

// Isolate a potentially blocking stdin read. The scanner never owns storage
// or server resources, and cannot block shutdown waiting on an idle pipe.
func scanInput(ctx context.Context, r io.Reader) <-chan input {
	ch := make(chan input)
	go func() {
		defer close(ch)
		scanner := bufio.NewScanner(r)
		ack := make(chan struct{})
		for scanner.Scan() {
			select {
			case ch <- input{line: scanner.Text(), ack: ack}:
			case <-ctx.Done():
				return
			}
			// Do not run Scan again while the caller retains an uncommitted
			// record. The scanner's own bounded byte buffer may contain
			// read-ahead; no additional token is consumed until acknowledged.
			select {
			case <-ack:
			case <-ctx.Done():
				return
			}
		}
		if err := scanner.Err(); err != nil {
			select {
			case ch <- input{err: err}:
			case <-ctx.Done():
			}
		}
	}()
	return ch
}

func expandPath(path string) string {
	if len(path) > 0 && path[0] == '~' {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, path[1:])
		}
	}
	return path
}

func openBrowser(url string) {
	var cmd *exec.Cmd

	switch runtime.GOOS {
	case "linux":
		cmd = exec.Command("xdg-open", url)
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		log.Printf("Cannot auto-open browser on %s. Please open: %s", runtime.GOOS, url)
		return
	}

	if err := cmd.Start(); err != nil {
		log.Printf("Failed to open browser: %v. Please open: %s", err, url)
	}
}
