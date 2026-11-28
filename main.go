// Command music-practice serves the scale-practice site: Go page shells and
// the Deno-bundled TypeScript that reads a MIDI instrument and grades playing.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/17xande-dev/music-practice/internal/account"
	"github.com/17xande-dev/music-practice/internal/config"
	"github.com/17xande-dev/music-practice/internal/db"
	"github.com/17xande-dev/music-practice/internal/handler"
	"github.com/17xande-dev/music-practice/internal/history"
	"github.com/17xande-dev/music-practice/internal/middleware"

	"github.com/17xande-dev/password"
)

func main() {
	dev := flag.Bool("dev", false, "read templates and static files from the source tree on every request")
	healthcheck := flag.Bool("healthcheck", false, "probe the running server's /healthz and exit 0 if healthy (see healthcheck.go)")
	migrateStatus := flag.Bool("migrate-status", false, "list each database migration as applied or pending, and exit")
	addAdminEmail := flag.String("add-admin", "", "create an admin `EMAIL` with a generated password, print it, and exit")
	resetEmail := flag.String("reset-password", "", "give `EMAIL` a new generated password, print it, end their sessions, and exit")
	checkOnly := flag.Bool("check-config", false, "validate the whole server configuration without opening the database or listening, and exit")
	flag.Parse()

	// Wins over every other mode: it is the deploy rehearsal, and must not
	// touch the database even when combined with -migrate-status or a user command.
	if *checkOnly {
		os.Exit(checkConfig(os.Stdout, os.Stderr))
	}

	// Each Argon2id hash uses about 64 MiB; keep the same memory cap for
	// the server and the account commands.
	password.SetConcurrency(3)

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if *healthcheck {
		cfg, err := config.Load()
		if err == nil {
			err = probe(cfg.Addr, 3*time.Second)
		}
		if err != nil {
			log.Error("unhealthy", "err", err)
			os.Exit(1)
		}
		return
	}
	if *addAdminEmail != "" || *resetEmail != "" {
		err := withStore(func(ctx context.Context, store *account.Store) error {
			if *addAdminEmail != "" {
				return addAdmin(ctx, store, *addAdminEmail, os.Stdout)
			}
			return resetPassword(ctx, store, *resetEmail, os.Stdout)
		})
		if err != nil {
			log.Error("account command", "err", err)
			os.Exit(1)
		}
		return
	}
	if *migrateStatus {
		if err := printMigrateStatus(); err != nil {
			log.Error("migrate-status", "err", err)
			os.Exit(1)
		}
		return
	}
	if err := run(log, *dev); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func newSiteHandler(cfg config.Config, log *slog.Logger, dev bool, accounts *account.Store, records *history.Store) (http.Handler, error) {
	h, err := handler.New(handler.Options{
		Log:      log,
		Dev:      dev,
		Accounts: accounts,
		History:  records,
		ClientIP: cfg.ClientIP,

		CookieSecure: cfg.CookieSecure,
		BaseURL:      cfg.BaseURL,
	})
	if err != nil {
		return nil, err
	}
	return h.Routes(), nil
}

func run(log *slog.Logger, dev bool) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	database, applied, err := openMigratedDB(cfg)
	for _, name := range applied {
		log.Info("migrated", "migration", name)
	}
	if err != nil {
		return err
	}
	defer database.Close()

	accounts := account.NewStore(database, cfg.Lifetimes)
	h, err := newSiteHandler(cfg, log, dev, accounts, history.NewStore(database))
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           middleware.SecurityHeaders(middleware.Policy{HSTS: cfg.HSTS})(h),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	loop, err := startBackups(ctx, log, database, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("backups: %w", err)
	}
	defer loop.Stop()
	stopMaintenance := startMaintenance(ctx, log, accounts.DeleteExpired)
	defer stopMaintenance()

	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.Addr, "dev", dev)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
	}

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// openMigratedDB opens the configured database and migrates it, under the
// migration lock; the flag commands share it with the server, so each refuses
// a missing DB_PATH the same way.
func openMigratedDB(cfg config.Config) (*sql.DB, []string, error) {
	if cfg.DBPath == "" {
		return nil, nil, errNoDBPath
	}
	return db.OpenMigrated(cfg.DBPath)
}

var errNoDBPath = errors.New("DB_PATH is not set: it names the SQLite file for accounts and history (e.g. /data/music-practice.db)")

func printMigrateStatus() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.DBPath == "" {
		return errNoDBPath
	}
	lines, err := db.StatusAt(cfg.DBPath)
	if err != nil {
		return err
	}
	for _, l := range lines {
		fmt.Println(l)
	}
	return nil
}

// withStore opens and migrates the database for a one-off command. Migrating
// here lets -add-admin run against a brand-new volume before the server's
// first start.
func withStore(fn func(context.Context, *account.Store) error) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	database, _, err := openMigratedDB(cfg)
	if err != nil {
		return err
	}
	defer database.Close()
	return fn(context.Background(), account.NewStore(database, cfg.Lifetimes))
}
