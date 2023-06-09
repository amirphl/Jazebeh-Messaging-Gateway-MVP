package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/adaptor"
	"github.com/jackc/pgx/v5"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

const version = "1.1.0"

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if e := run(os.Args[1:]); e != nil {
		slog.Error("command failed", "error", safeError(e))
		os.Exit(1)
	}
}
func safeError(e error) string {
	var p *AppError
	if errors.As(e, &p) {
		return p.Code
	} // only known configuration/admin errors should be printed separately; SQL/provider errors may contain PII.
	return "operation failed; inspect configuration and local database diagnostics"
}
func run(args []string) error {
	if len(args) > 0 && (args[0] == "--version" || args[0] == "version") {
		fmt.Println(version)
		return nil
	}
	if len(args) > 0 && args[0] == "healthcheck" {
		port := os.Getenv("APP_PORT")
		if port == "" {
			port = "8080"
		}
		client := &http.Client{Timeout: 2 * time.Second}
		res, e := client.Get("http://127.0.0.1:" + port + "/health")
		if e != nil {
			return e
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			return errors.New("unhealthy")
		}
		return nil
	}
	if len(args) > 0 && args[0] == "admin-account" {
		return provision(args[1:])
	}
	cfg, e := loadConfig()
	if e != nil {
		fmt.Fprintln(os.Stderr, e)
		return e
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	start, cancel := context.WithTimeout(ctx, 60*time.Second)
	s, e := openStore(start, cfg)
	cancel()
	if e != nil {
		return e
	}
	defer s.pool.Close()
	cmd := "serve"
	if len(args) > 0 {
		cmd = args[0]
	}
	if cmd == "migrate" || cmd == "serve" {
		c, cancel := context.WithTimeout(ctx, 30*time.Minute)
		e = s.migrate(c)
		cancel()
		if e != nil {
			return e
		}
		if cmd == "migrate" {
			return nil
		}
	}
	if cmd == "admin-check" {
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return (&panel{store: s}).validateStartup(c, true)
	}
	if cmd == "admin-serve" {
		return serveConsole(ctx, s)
	}
	if cmd == "admin" {
		timeout := 30 * time.Second
		if len(args) > 1 && args[1] == "wallet-reconcile" {
			timeout = 10 * time.Minute
		}
		c, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return admin(c, s, cfg, args[1:])
	}
	if cmd != "serve" {
		return errors.New("unknown command")
	}
	ctx, cancelService := context.WithCancelCause(ctx)
	defer cancelService(nil)
	provider := newCandoo(cfg)
	defer provider.client.CloseIdleConnections()
	workers := newWorkers(s, provider, cfg)
	api, e := newAPI(ctx, s, workers, cfg)
	if e != nil {
		return e
	}
	workers.launch(ctx, workers.maintenance)
	workers.launch(ctx, func(ctx context.Context) {
		for ctx.Err() == nil {
			lockCtx, release := context.WithTimeout(ctx, 5*time.Second)
			session, err := acquireGatewaySession(lockCtx, s)
			release()
			if err != nil {
				if !sleep(ctx, 3*time.Second) {
					return
				}
				continue
			}
			defer func() {
				session.mu.Lock()
				defer session.mu.Unlock()
				_ = session.conn.Close(context.Background())
			}()
			slog.Info("worker leadership acquired")
			workers.start(ctx, session)
			if err = session.monitor(ctx); err != nil {
				cancelService(err)
			}
			return
		}
	})
	// The handler boundary uses net/http semantics, adapted once to Fiber v3.
	app := newFiberApp(api, cfg)
	done := make(chan error, 1)
	go func() { done <- app.Listen(":"+cfg.Port, fiber.ListenConfig{DisableStartupMessage: true}) }()
	slog.Info("gateway started", "version", version, "port", cfg.Port, "send_enabled", cfg.SendEnabled, "inbound_enabled", cfg.InboundEnabled)
	select {
	case <-ctx.Done():
		if !errors.Is(context.Cause(ctx), context.Canceled) {
			e = context.Cause(ctx)
		}
	case e = <-done:
		stop()
	}
	cancelService(nil)
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelShutdown()
	_ = app.ShutdownWithContext(shutdownCtx)
	workers.wg.Wait()
	return e
}

// Use the lock-owning session for every durable submit decision. A reconnected
// pool can claim a job, but cannot authorize a provider send after session loss.
type gatewaySession struct {
	retention time.Duration
	conn      *pgx.Conn
	mu        sync.Mutex // pgx.Conn supports one operation at a time
}

func acquireGatewaySession(ctx context.Context, s *Store) (*gatewaySession, error) {
	conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig)
	if err != nil {
		return nil, err
	}
	var locked bool
	err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(861927122)`).Scan(&locked)
	if err != nil || !locked {
		conn.Close(context.Background())
		if err != nil {
			return nil, err
		}
		return nil, errors.New("another application instance is active")
	}
	return &gatewaySession{conn: conn, retention: s.cfg.UnknownAfter}, nil
}

func (session *gatewaySession) monitor(ctx context.Context) error {
	for sleep(ctx, time.Second) {
		session.mu.Lock()
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := session.conn.Ping(probe)
		cancel()
		session.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			slog.Error("gateway lock session lost")
			return errors.New("gateway lock session lost")
		}
	}
	return nil
}

func newFiberApp(api *API, cfg Config) *fiber.App {
	app := fiber.New(fiber.Config{
		BodyLimit: cfg.BodyMax, ReadTimeout: 15 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: 60 * time.Second, CaseSensitive: true, StrictRouting: true, Concurrency: cfg.HTTPConcurrency,
		ErrorHandler: fiberErrorHandler,
	})
	app.Use(adaptor.HTTPHandler(api))
	return app
}

func fiberErrorHandler(c fiber.Ctx, err error) error {
	status, code, detail := http.StatusInternalServerError, "INTERNAL_ERROR", "Unexpected internal error."
	var fiberErr *fiber.Error
	if errors.As(err, &fiberErr) {
		status, code, detail = fiberErr.Code, "REQUEST_FAILED", http.StatusText(fiberErr.Code)+"."
	}
	switch status {
	case http.StatusBadRequest:
		code = "INVALID_REQUEST"
	case http.StatusNotFound:
		code = "NOT_FOUND"
	case http.StatusMethodNotAllowed:
		code = "METHOD_NOT_ALLOWED"
	case http.StatusRequestEntityTooLarge:
		code, detail = "PAYLOAD_TOO_LARGE", "Request body is too large."
	case http.StatusServiceUnavailable:
		code, detail = "OVERLOADED", "Too many concurrent requests."
	}
	rid := uuid()
	c.Set("X-Request-Id", rid)
	c.Set("Cache-Control", "no-store")
	c.Set("X-Content-Type-Options", "nosniff")
	if status == http.StatusServiceUnavailable {
		c.Set("Retry-After", "1")
	}
	if err := c.Status(status).JSON(Problem{Type: "about:blank", Title: http.StatusText(status), Status: status, Detail: &detail, Code: code, RequestID: rid}); err != nil {
		return err
	}
	c.Set("Content-Type", "application/problem+json")
	return nil
}
