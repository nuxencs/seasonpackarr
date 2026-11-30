// Copyright (c) 2023 - 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/buildinfo"
	"github.com/nuxencs/seasonpackarr/internal/config"
	"github.com/nuxencs/seasonpackarr/internal/discovery"
	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/http"
	"github.com/nuxencs/seasonpackarr/internal/inventory"
	"github.com/nuxencs/seasonpackarr/internal/logger"
	"github.com/nuxencs/seasonpackarr/internal/notification"
	"github.com/nuxencs/seasonpackarr/internal/state"
	"github.com/nuxencs/seasonpackarr/internal/torrentclient"

	"github.com/spf13/cobra"
)

const serverShutdownTimeout = 15 * time.Second

type managedServer interface {
	Open(ctx context.Context) error
	Shutdown(ctx context.Context) error
}

func newStartCommand(environ []string) *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:     "start",
		Short:   "Start seasonpackarr",
		GroupID: "service",
		Args:    cobra.NoArgs,
		Example: "  seasonpackarr start --config ./config",
		RunE: func(cmd *cobra.Command, args []string) error {
			// Only start creates a missing config.yaml, and only in a directory that the operator named.
			cfg, err := config.New(config.Input{ConfigDir: configPath, Environ: environ, Version: buildinfo.Version, CreateFile: configPath != ""})
			if err != nil {
				// No service logger exists yet. A warning can explain the load error, and a failed write must not hide it.
				for _, name := range config.UnknownEnvironmentVariables(environ) {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: unknown environment variable %s; seasonpackarr ignores it\n", name)
				}
				return err
			}
			snapshot := cfg.Snapshot()
			configDir := cmp.Or(snapshot.ConfigPath, configPath)
			// A relative logPath goes beside config.yaml, as the database does. The systemd unit runs in "/".
			if snapshot.LogPath != "" && !filepath.IsAbs(snapshot.LogPath) && configDir != "" {
				snapshot.LogPath = filepath.Join(configDir, snapshot.LogPath)
			}

			// init new logger
			log := logger.New(&snapshot)

			log.Info().Msgf("Starting seasonpackarr")
			log.Info().Msgf("Version: %s", buildinfo.Version)
			log.Info().Msgf("Commit: %s", buildinfo.Commit)
			log.Info().Msgf("Build date: %s", buildinfo.Date)
			log.Info().Msgf("Log-level: %s", snapshot.LogLevel)
			for _, name := range config.UnknownEnvironmentVariables(environ) {
				log.Warn().Str("variable", name).Msg("unknown environment variable; seasonpackarr ignores it - remove or rename it (see the configuration guide)")
			}
			config.LogInventoryScopeWarnings(log, snapshot)

			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM)
			defer stop()

			inv := inventory.New(torrentclient.New, log)
			// The watch stops with the signal context.
			if err := cfg.Watch(ctx, log, reloadParties(log, inv)...); err != nil {
				return fmt.Errorf("failed to start config reload watcher: %w", err)
			}

			// init notification sender
			noti := notification.NewSender(log, cfg)

			path, err := state.Path(configDir, func(key string) string { return getenv(environ, key) })
			if err != nil {
				return err
			}
			store, err := state.Open(cmd.Context(), path, log.With().Logger())
			if err != nil {
				return fmt.Errorf("open database %q: %w", path, err)
			}
			defer func() {
				if err := store.Close(); err != nil {
					log.Error().Err(err).Msg("could not close database")
				}
			}()
			// A nil transport selects the default HTTP transport.
			source := discovery.New(store, log, nil)
			srv := http.NewServer(log, cfg, noti, source, inv)

			if err := runServer(ctx, srv); err != nil {
				return err
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&configPath, "config", "c", "", "configuration directory (creates config.yaml if missing)")
	return cmd
}

// reloadParties returns the parties of a config reload in call order. No party runs at the start, so the start
// command sets the first log level and logs the first inventory scope warnings itself.
func reloadParties(log logger.Logger, inv *inventory.Store) []func(domain.Config) {
	return []func(domain.Config){
		func(reloaded domain.Config) { log.SetLogLevel(reloaded.LogLevel) },
		func(reloaded domain.Config) { config.LogInventoryScopeWarnings(log, reloaded) },
		cleanUpInventory(log, inv),
	}
}

// cleanUpInventory returns the reload party that drops the inventories of clients that the new snapshot removed or changed.
func cleanUpInventory(log logger.Logger, inv *inventory.Store) func(domain.Config) {
	return func(reloaded domain.Config) {
		dropped, err := inv.CleanUp(reloaded)
		if len(dropped) > 0 {
			log.Debug().Strs("clients", dropped).Msg("dropped caches of removed or changed clients")
		}
		if err != nil {
			log.Warn().Err(err).Msg("could not close a removed torrent client")
		}
	}
}

func runServer(ctx context.Context, srv managedServer) error {
	serverErr := make(chan error, 1)
	go func() {
		serverErr <- srv.Open(ctx)
	}()

	select {
	case err := <-serverErr:
		// Open names the cause: a listen error with its fix, or a server that stopped unexpectedly.
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serverShutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("could not shut down server: %w", err)
	}

	select {
	case err := <-serverErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("server stopped during shutdown: %w", err)
		}
	default:
	}
	return nil
}
