package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata"

	_ "github.com/lib/pq"
	"github.com/nanorouter/nanorouter/internal/router"
	_ "github.com/ncruces/go-sqlite3/driver"
	"github.com/spf13/cobra"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// version 由构建期 ldflags 注入（-X main.version=...），未注入时显示 dev。
var version = "dev"

// newRootCommand 组装根命令：不带子命令时启动网关服务，--version 查看版本。
func newRootCommand() *cobra.Command {
	var configPath string
	var debug bool
	root := &cobra.Command{
		Use:     "nanorouter",
		Short:   "OpenAI/Anthropic-compatible LLM routing gateway",
		Version: version,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runServer(configPath, debug)
		},
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.Flags().StringVarP(&configPath, "config", "c", "config.yaml", "path to YAML configuration")
	root.Flags().BoolVar(&debug, "debug", false, "enable colored console debug logs")
	root.AddCommand(newLoginCommand())
	root.CompletionOptions.DisableDefaultCmd = true
	return root
}

// newLoginCommand 组装 login 命令组。
func newLoginCommand() *cobra.Command {
	login := &cobra.Command{
		Use:   "login",
		Short: "Log in to a provider and store its credential",
		Long: `Run a provider-specific authorization flow and store the exchanged
credential under ~/.nanorouter/ for gateway candidates to read back.`,
	}
	login.AddCommand(newLoginZcodeCommand())
	login.AddCommand(newLoginMistralCommand())
	login.AddCommand(newLoginQwenCommand())
	return login
}

func main() {
	if err := newRootCommand().Execute(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func runServer(configPath string, debug bool) error {
	cfg, err := router.LoadConfig(configPath)
	if err != nil {
		logger, _ := zap.NewProduction()
		logger.Fatal("load configuration failed", zap.Error(err))
	}
	logger, err := newLogger(cfg.Logging.Level, cfg.Logging.Format, cfg.Logging.ColorEnabled(), debug)
	if err != nil {
		panic(err)
	}
	defer func() { _ = logger.Sync() }()

	message := func(english, chinese string) string {
		if cfg.Logging.Language == "zh-CN" {
			return chinese
		}
		return english
	}
	dsn, err := cfg.Database.ResolveDSN()
	if err != nil {
		logger.Fatal(message("resolve database DSN failed", "解析数据库 DSN 失败"), zap.Error(err))
	}
	db, err := sql.Open(cfg.Database.SQLDriver(), dsn)
	if err != nil {
		logger.Fatal(message("open database failed", "打开数据库失败"), zap.Error(err))
	}
	defer db.Close()
	if cfg.Database.SQLDriver() == "sqlite3" {
		// SQLite 单写者限制：串行化连接并开启 WAL + busy_timeout，避免并发写入撞 SQLITE_BUSY。
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(`PRAGMA journal_mode=WAL`); err != nil {
			logger.Warn(message("enable sqlite WAL failed", "开启 SQLite WAL 失败"), zap.Error(err))
		}
		if _, err := db.Exec(`PRAGMA busy_timeout=5000`); err != nil {
			logger.Warn(message("set sqlite busy_timeout failed", "设置 SQLite busy_timeout 失败"), zap.Error(err))
		}
	}
	if err := router.Migrate(context.Background(), db); err != nil {
		logger.Fatal(message("migrate database failed", "迁移数据库失败"), zap.Error(err))
	}

	srv, err := router.NewWithLogger(cfg, db, logger)
	if err != nil {
		logger.Fatal(message("create router failed", "创建路由器失败"), zap.Error(err))
	}
	server := &http.Server{Addr: cfg.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	logger.Info(message("nanorouter started", "nanorouter 已启动"),
		zap.String("version", version),
		zap.String("listen", cfg.Listen), zap.String("database_driver", cfg.Database.Driver))
	runErr := make(chan error, 1)
	go func() { runErr <- server.ListenAndServe() }()
	shutdownSignal, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	var serveErr error
	select {
	case err := <-runErr:
		if !errors.Is(err, http.ErrServerClosed) {
			serveErr = err
			logger.Error(message("server stopped unexpectedly", "服务器意外停止"), zap.Error(err))
		}
	case <-shutdownSignal.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error(message("HTTP shutdown failed", "HTTP 服务关闭失败"), zap.Error(err))
		}
		cancel()
	}
	ledgerCtx, cancelLedger := context.WithTimeout(context.Background(), 5*time.Second)
	if err := srv.Close(ledgerCtx); err != nil {
		logger.Error(message("ledger flush failed", "账本排空失败"), zap.Error(err))
	}
	cancelLedger()
	return serveErr
}

func newLogger(levelName, format string, color, debug bool) (*zap.Logger, error) {
	level := zap.InfoLevel
	if err := level.UnmarshalText([]byte(levelName)); err != nil {
		return nil, err
	}
	if debug {
		level = zap.DebugLevel
		return zap.New(zapcore.NewCore(newTextEncoder(true), zapcore.Lock(os.Stderr), level)), nil
	}
	if format == "text" {
		return zap.New(zapcore.NewCore(newTextEncoder(color), zapcore.Lock(os.Stderr), level)), nil
	}
	logConfig := zap.NewProductionConfig()
	logConfig.EncoderConfig.TimeKey = "time"
	logConfig.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
	logConfig.EncoderConfig.LevelKey = "level"
	logConfig.EncoderConfig.EncodeLevel = zapcore.CapitalLevelEncoder
	logConfig.DisableCaller = true
	logConfig.DisableStacktrace = true
	logConfig.Level = zap.NewAtomicLevelAt(level)
	return logConfig.Build()
}
