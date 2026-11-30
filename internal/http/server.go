// Copyright (c) 2021 - 2026, Ludvig Lundgren and the autobrr contributors.
// Code is slightly modified for use with seasonpackarr
// SPDX-License-Identifier: GPL-2.0-or-later

package http

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/nuxencs/seasonpackarr/internal/config"
	"github.com/nuxencs/seasonpackarr/internal/discovery"
	"github.com/nuxencs/seasonpackarr/internal/domain"
	"github.com/nuxencs/seasonpackarr/internal/errtrace"
	"github.com/nuxencs/seasonpackarr/internal/inventory"
	"github.com/nuxencs/seasonpackarr/internal/logger"
	"github.com/nuxencs/seasonpackarr/internal/seasonpack"

	"github.com/gin-contrib/requestid"
	"github.com/gin-gonic/gin"
)

var ErrServerClosed = http.ErrServerClosed

type Server struct {
	log   logger.Logger
	cfg   config.Provider
	inv   *inventory.Store
	tasks *taskGroup
	noti  *notifier
	// processor runs the stages for the webhook handlers and for search, so
	// both share its import plans and its endpoint import locks.
	processor *seasonpack.Processor
	search    *searchRunner
	// lifecycleTasks holds the search schedule, the startup inventory read, and the source folder scan schedule.
	// Shutdown cancels them first, so they cannot hold the HTTP drain.
	lifecycleTasks *taskGroup

	httpServer http.Server
}

// NewServer creates the server. inv holds the client inventories that the
// webhooks and search share. source is the Prowlarr discovery source of search.
func NewServer(log logger.Logger, config config.Provider, notification domain.Sender, source *discovery.Source, inv *inventory.Store) *Server {
	tasks := newTaskGroup()
	noti := &notifier{sender: notification, tasks: tasks}
	processor := seasonpack.New(log, inv)
	return &Server{
		log:            log,
		cfg:            config,
		inv:            inv,
		tasks:          tasks,
		noti:           noti,
		processor:      processor,
		search:         &searchRunner{log: log, cfg: config, inv: inv, processor: processor, noti: noti, source: source},
		lifecycleTasks: newTaskGroup(),
	}
}

func (s *Server) Open(ctx context.Context) error {
	s.lifecycleTasks.Go(func(searchCtx context.Context) {
		stop := context.AfterFunc(ctx, s.lifecycleTasks.cancel)
		defer stop()
		s.search.schedule(searchCtx)
	})
	s.lifecycleTasks.Go(func(warmCtx context.Context) {
		s.inv.ReadAtStartup(warmCtx, s.cfg)
	})
	s.lifecycleTasks.Go(func(scanCtx context.Context) {
		s.inv.ScheduleSourceFolderScans(scanCtx, s.cfg)
	})
	defer s.lifecycleTasks.cancel()
	snapshot := s.cfg.Snapshot()
	listener, err := listen(ctx, s.log, new(net.ListenConfig).Listen, snapshot.Host, snapshot.Port)
	if err != nil {
		return err
	}

	s.log.Info().Msgf("Starting server on %s", listener.Addr().String())

	s.httpServer = http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}

	// A Serve error comes after a good listen, so it starts no second listen.
	if err := s.httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return errtrace.WithStack(fmt.Errorf("server stopped unexpectedly: %w", err))
	}

	return nil
}

// listenFunc has the signature of (*net.ListenConfig).Listen, so the tests can make a listen fail.
type listenFunc func(ctx context.Context, network, address string) (net.Listener, error)

// listen opens the API listener. For a wildcard host, tcp listens on IPv4 and IPv6. It fails where IPv6 is broken, or
// where only the IPv6 port is in use, so a wildcard host retries with tcp4. A fixed host makes one try.
func listen(ctx context.Context, log logger.Logger, listenFn listenFunc, host string, port int) (net.Listener, error) {
	// A config can hold an IPv6 host with brackets ("[::1]"), and JoinHostPort adds them again.
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	listener, err := listenFn(ctx, "tcp", addr)
	if err == nil {
		return listener, nil
	}
	inUse := addrInUse(err)
	if inUse {
		err = fmt.Errorf("%w; stop the other program on this port, or set port (SEASONPACKARR__PORT) to a free port", err)
	}
	if host != "" && !net.ParseIP(host).IsUnspecified() {
		return nil, err
	}
	listener, retryErr := listenFn(ctx, "tcp4", addr)
	if retryErr == nil {
		log.Warn().Err(err).Msgf("could not listen on %s with tcp, so the server listens with tcp4 only", addr)
		return listener, nil
	}
	// A port in use on both networks is one fact, and the returned error already names it.
	if !inUse || !addrInUse(retryErr) {
		log.Warn().Err(err).Msgf("could not listen on %s with tcp", addr)
		log.Warn().Err(retryErr).Msgf("could not listen on %s with tcp4", addr)
	}
	return nil, err
}

// addrInUse reports whether err comes from a listen on a port in use. The error differs on Windows, see errAddrInUse.
func addrInUse(err error) bool {
	return errors.Is(err, errAddrInUse)
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.log.Info().Msg("Shutting down the server gracefully...")
	var shutdownErrors []error
	s.lifecycleTasks.cancel()
	if err := s.httpServer.Shutdown(ctx); err != nil {
		shutdownErrors = append(shutdownErrors, errtrace.WithStack(fmt.Errorf("failed to shutdown server: %w", err)))
	}
	if err := s.lifecycleTasks.Wait(ctx); err != nil {
		shutdownErrors = append(shutdownErrors, fmt.Errorf("failed to stop search and startup tasks: %w", err))
	}
	if err := s.tasks.Wait(ctx); err != nil {
		shutdownErrors = append(shutdownErrors, errtrace.WithStack(fmt.Errorf("failed to finish background tasks: %w", err)))
	}
	return errors.Join(shutdownErrors...)
}

func (s *Server) Handler() http.Handler {
	// disable debug mode
	gin.SetMode(gin.ReleaseMode)

	g := gin.New()

	g.Use(gin.Recovery())
	g.Use(requestid.New())
	g.Use(CorsMiddleware())
	g.Use(LoggerMiddleware(s.log))

	api := g.Group("/api")
	{
		newHealthHandler().Routes(api.Group("/healthz"))

		api.Use(s.AuthMiddleware())
		{
			newWebhookHandler(s.log, s.cfg, s.inv, s.processor, s.noti).Routes(api.Group("/"))
			api.POST("/search", s.search.handler)
		}
	}

	return g
}
