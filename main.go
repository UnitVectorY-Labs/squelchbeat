package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/UnitVectorY-Labs/squelchbeat/internal/collector"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/config"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/db"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/ingest"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/storage"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/web"
	"github.com/UnitVectorY-Labs/squelchbeat/internal/worker"
)

// Version is set at build time via -ldflags.
var Version = "dev"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	subcmd := os.Args[1]
	args := os.Args[2:]

	if subcmd == "version" || subcmd == "--version" || subcmd == "-v" {
		fmt.Printf("squelchbeat %s\n", Version)
		return
	}
	if subcmd == "help" || subcmd == "--help" || subcmd == "-h" {
		printUsage()
		return
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "configuration error: %v\n", err)
		os.Exit(1)
	}
	logger := newLogger(cfg.LogLevel)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	switch subcmd {
	case "migrate":
		err = runMigrate(ctx, cfg, args, logger)
	case "ingest":
		err = runIngest(ctx, cfg, logger)
	case "worker":
		err = runWorker(ctx, cfg, logger)
	case "web":
		err = runWeb(ctx, cfg, logger)
	case "all":
		err = runAll(ctx, cfg, logger)
	case "ship-p25":
		err = runShipP25(ctx, args, logger)
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n", subcmd)
		printUsage()
		os.Exit(1)
	}

	if err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("command failed", "subcommand", subcmd, "err", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintf(os.Stderr, `squelchbeat %s

Usage:
  squelchbeat <command> [flags]

Commands:
  migrate    Apply PostgreSQL migrations (optional --registry <file>) and exit
  ingest     Run the authenticated bidirectional gRPC collector ingest service
  worker     Run the asynchronous DSP, STT, GC, and reconciliation worker
  web        Run the uvy-design web UI, SSE live feed, and audio playback server
  all        Run ingest, worker, and web in one process (local development)
  ship-p25   Run the durable SQLite outbox shipper for P25 trunk-recorder
  version    Print version and exit
`, Version)
}

func newLogger(levelStr string) *slog.Logger {
	var lvl slog.Level
	switch levelStr {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func runMigrate(ctx context.Context, cfg *config.Config, args []string, logger *slog.Logger) error {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	registryPath := fs.String("registry", "", "optional path to radio-registry.json to provision systems, sites, and collectors")
	_ = fs.Parse(args)

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	logger.Info("applying PostgreSQL migrations")
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}
	if *registryPath != "" {
		logger.Info("applying radio registry", "path", *registryPath)
		if err := db.ApplyRegistryFile(ctx, pool, *registryPath); err != nil {
			return err
		}
	}
	logger.Info("migration complete")
	return nil
}

func runIngest(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.CheckSchemaVersion(ctx, pool); err != nil {
		return err
	}

	stores, err := storage.NewRegistry(ctx, cfg)
	if err != nil {
		return err
	}
	tokens, err := ingest.LoadTokenRegistry(cfg.IngestTokensFile)
	if err != nil {
		return err
	}

	// Reload token registry atomically on SIGHUP.
	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-sighup:
				if err := tokens.Reload(); err != nil {
					logger.Error("failed reloading ingest tokens on SIGHUP", "err", err)
				} else {
					logger.Info("reloaded ingest tokens on SIGHUP")
				}
			}
		}
	}()

	srv := ingest.NewServer(pool, stores, tokens, cfg, logger)
	return srv.Run(ctx, cfg.IngestAddr)
}

func runWorker(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.CheckSchemaVersion(ctx, pool); err != nil {
		return err
	}

	stores, err := storage.NewRegistry(ctx, cfg)
	if err != nil {
		return err
	}
	w := worker.New(pool, stores, cfg, logger)
	return w.Run(ctx)
}

func runWeb(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.CheckSchemaVersion(ctx, pool); err != nil {
		return err
	}

	stores, err := storage.NewRegistry(ctx, cfg)
	if err != nil {
		return err
	}
	srv, err := web.NewServer(pool, stores, cfg, Version, logger)
	if err != nil {
		return err
	}
	return srv.Run(ctx)
}

func runAll(ctx context.Context, cfg *config.Config, logger *slog.Logger) error {
	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}
	stores, err := storage.NewRegistry(ctx, cfg)
	if err != nil {
		return err
	}
	tokens, err := ingest.LoadTokenRegistry(cfg.IngestTokensFile)
	if err != nil {
		return err
	}

	ingSrv := ingest.NewServer(pool, stores, tokens, cfg, logger)
	wrk := worker.New(pool, stores, cfg, logger)
	webSrv, err := web.NewServer(pool, stores, cfg, Version, logger)
	if err != nil {
		return err
	}

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup
	errCh := make(chan error, 3)

	wg.Add(3)
	go func() {
		defer wg.Done()
		if err := ingSrv.Run(subCtx, cfg.IngestAddr); err != nil {
			errCh <- err
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		if err := wrk.Run(subCtx); err != nil {
			errCh <- err
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		if err := webSrv.Run(subCtx); err != nil {
			errCh <- err
			cancel()
		}
	}()

	wg.Wait()
	select {
	case err := <-errCh:
		return err
	default:
		return nil
	}
}

func runShipP25(ctx context.Context, args []string, logger *slog.Logger) error {
	fs := flag.NewFlagSet("ship-p25", flag.ExitOnError)
	insecureFlag := fs.Bool("insecure", envBoolDefault("INGEST_INSECURE", false), "use plaintext HTTP/2 gRPC (trusted LAN/proxy only)")
	_ = fs.Parse(args)

	collectorID := strings.TrimSpace(os.Getenv("COLLECTOR_ID"))
	target := strings.TrimSpace(os.Getenv("INGEST_TARGET"))
	tokenFile := strings.TrimSpace(os.Getenv("INGEST_TOKEN_FILE"))
	if collectorID == "" || target == "" || tokenFile == "" {
		return errors.New("COLLECTOR_ID, INGEST_TARGET, and INGEST_TOKEN_FILE are required")
	}

	maxBytes, _ := strconv.ParseInt(os.Getenv("COLLECTOR_OUTBOX_MAX_BYTES"), 10, 64)
	minFree, _ := strconv.ParseInt(os.Getenv("COLLECTOR_MIN_FREE_BYTES"), 10, 64)
	ackedRet, _ := strconv.Atoi(os.Getenv("COLLECTOR_ACKED_RETENTION_HOURS"))

	outbox, err := collector.OpenOutbox(collector.OutboxConfig{
		StateDir:            os.Getenv("COLLECTOR_STATE_DIR"),
		MaxBytes:            maxBytes,
		MinFreeBytes:        minFree,
		OverflowPolicy:      os.Getenv("COLLECTOR_OVERFLOW_POLICY"),
		AckedRetentionHours: ackedRet,
	})
	if err != nil {
		return err
	}
	defer func() { _ = outbox.Close() }()

	host := strings.TrimSpace(os.Getenv("COLLECTOR_HOST"))
	if host == "" {
		host, _ = os.Hostname()
	}

	maxAgeHours, _ := strconv.Atoi(os.Getenv("TRUNK_MAX_AGE_HOURS"))
	trCfg := collector.TrunkRecorderConfig{
		CollectorID:   collectorID,
		CollectorName: strings.TrimSpace(os.Getenv("COLLECTOR_NAME")),
		Host:          host,
		LogDir:        strings.TrimSpace(os.Getenv("TRUNK_LOG_DIR")),
		LogZone:       strings.TrimSpace(os.Getenv("TRUNK_LOG_ZONE")),
		RecordingsDir: strings.TrimSpace(os.Getenv("TRUNK_RECORDINGS_DIR")),
		TrunkConfig:   strings.TrimSpace(os.Getenv("TRUNK_CONFIG")),
		TalkgroupsCSV: strings.TrimSpace(os.Getenv("TALKGROUPS_CSV")),
		SystemSlug:    strings.TrimSpace(os.Getenv("SYSTEM_SLUG")),
		SiteSlug:      strings.TrimSpace(os.Getenv("SITE_SLUG")),
		SystemMap:     parseKVMap(os.Getenv("SYSTEM_MAP")),
		SiteMap:       parseKVMap(os.Getenv("SITE_MAP")),
		MaxAgeHours:   maxAgeHours,
	}

	go collector.RunTrunkRecorderAdapter(ctx, trCfg, outbox, logger)

	shipper := &collector.Shipper{
		CollectorID: collectorID,
		Target:      target,
		TokenFile:   tokenFile,
		Insecure:    *insecureFlag,
		Outbox:      outbox,
		HeartbeatFn: collector.BuildTrunkRecorderHeartbeat(trCfg),
		Logger:      logger,
	}
	return shipper.Run(ctx)
}

func envBoolDefault(key string, def bool) bool {
	v := strings.TrimSpace(strings.ToLower(os.Getenv(key)))
	if v == "1" || v == "true" || v == "yes" {
		return true
	}
	if v == "0" || v == "false" || v == "no" {
		return false
	}
	return def
}

func parseKVMap(s string) map[string]string {
	out := make(map[string]string)
	for _, pair := range strings.Split(s, ",") {
		parts := strings.SplitN(strings.TrimSpace(pair), "=", 2)
		if len(parts) == 2 {
			k := strings.TrimSpace(parts[0])
			v := strings.TrimSpace(parts[1])
			if k != "" && v != "" {
				out[k] = v
			}
		}
	}
	return out
}
