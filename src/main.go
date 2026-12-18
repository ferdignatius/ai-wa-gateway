package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/joho/godotenv"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types/events"
	_ "modernc.org/sqlite"
	"rsc.io/qr"
)

const version = "2.0.0"
const shutdownDrainTimeout = 2 * time.Minute

type config struct {
	endpoint, token, model, prompt, host, port, authDir string
	rate                                                int
	disconnectTimeout                                   time.Duration
	allowedUsers                                        map[string]struct{}
	sendToken, sendPort                                 string
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func readConfig() (config, error) {
	cfg := config{endpoint: os.Getenv("BACKEND_URL"), token: os.Getenv("BACKEND_TOKEN"),
		model: envOr("HERMES_MODEL", "hermes"), prompt: os.Getenv("HERMES_SYSTEM_PROMPT"),
		host: envOr("HOST", "0.0.0.0"), port: envOr("PORT", "13001"),
		authDir: envOr("WHATSMEOW_AUTH_DIR", ".whatsmeow_auth"), rate: 100, disconnectTimeout: time.Minute}
	allowedUsers, err := parseAllowedUsers(os.Getenv("WHATSAPP_ALLOWED_USERS"))
	if err != nil {
		return cfg, err
	}
	cfg.allowedUsers = allowedUsers
	if os.Getenv("HERMES_ENABLED") != "false" {
		cfg.endpoint = envOr("HERMES_URL", cfg.endpoint)
		cfg.token = envOr("HERMES_TOKEN", cfg.token)
	}
	if cfg.endpoint == "" || cfg.token == "" {
		return cfg, errors.New("backend URL and token are required")
	}
	if err := validateBackendURL(cfg.endpoint, os.Getenv("ALLOW_PRIVATE_BACKEND") == "true"); err != nil {
		return cfg, err
	}
	if rate, err := strconv.Atoi(os.Getenv("RATE_LIMIT")); err == nil && rate >= 0 {
		cfg.rate = rate
	}
	if delay, err := time.ParseDuration(envOr("DISCONNECT_EXIT_MS", "60000") + "ms"); err == nil && delay > 0 {
		cfg.disconnectTimeout = delay
	}
	if port, err := strconv.Atoi(cfg.port); err != nil || port < 1 || port > 65535 {
		return cfg, errors.New("PORT must be between 1 and 65535")
	}
	if cfg.sendToken = os.Getenv("WHATSAPP_SEND_TOKEN"); cfg.sendToken != "" {
		cfg.sendPort = envOr("WHATSAPP_SEND_PORT", "13002")
		port, portErr := strconv.Atoi(cfg.sendPort)
		healthPort, _ := strconv.Atoi(cfg.port)
		if portErr != nil || port < 1 || port > 65535 || port == healthPort {
			return cfg, errors.New("WHATSAPP_SEND_PORT must be between 1 and 65535 and differ from PORT")
		}
		if !validSendToken(cfg.sendToken) || cfg.sendToken == cfg.token {
			return cfg, errors.New("WHATSAPP_SEND_TOKEN must be a separate token without whitespace")
		}
	}
	return cfg, nil
}

func validateBackendURL(raw string, allowPrivate bool) error {
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil ||
		(endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return errors.New("backend URL must be an HTTP(S) URL without credentials")
	}
	if strings.HasSuffix(strings.TrimRight(endpoint.Path, "/"), "/v1/responses") {
		return errors.New("backend URL /v1/responses is unsupported; use /v1/chat/completions or a webhook")
	}
	host := strings.ToLower(strings.TrimSuffix(endpoint.Hostname(), "."))
	ip, _ := netip.ParseAddr(host)
	ip = ip.Unmap()
	if !allowPrivate && (host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast()) {
		return errors.New("private backend host requires ALLOW_PRIVATE_BACKEND=true")
	}
	return nil
}

func openDeviceStore(ctx context.Context, dir string) (*sqlstore.Container, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(filepath.Join(dir, "session.db"))
	if err != nil {
		return nil, err
	}
	file, err := os.OpenFile(abs, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err = file.Close(); err != nil {
		return nil, err
	}
	path := filepath.ToSlash(abs)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	dsn := url.URL{Scheme: "file", Path: path,
		RawQuery: "_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"}
	return sqlstore.New(ctx, "sqlite", dsn.String(), nil)
}

func healthHandler(ready *atomic.Bool, gateway *whatsappGateway, backend *httpBackend) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" && r.URL.Path != "/readyz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		isStopping := gateway.stopping.Load()
		isReady := ready.Load() && !isStopping
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/readyz" && !isReady {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(struct {
			Ready        bool   `json:"ready"`
			Stopping     bool   `json:"stopping"`
			Pending      int32  `json:"pending"`
			Version      string `json:"version"`
			Backend      string `json:"backend_status"`
			QueueDropped uint64 `json:"queue_dropped"`
		}{
			Ready: isReady, Stopping: isStopping, Pending: gateway.pending.Load(),
			Version: version, Backend: backend.status(), QueueDropped: gateway.queueDropped.Load(),
		})
	})
}

func showQR(code string) error {
	matrix, err := qr.Encode(code, qr.M)
	if err != nil {
		return err
	}
	var display strings.Builder
	for y := -4; y < matrix.Size+4; y += 2 {
		display.WriteString("\x1b[30;47m")
		for x := -4; x < matrix.Size+4; x++ {
			switch upper, lower := matrix.Black(x, y), matrix.Black(x, y+1); {
			case upper && lower:
				display.WriteRune('█')
			case upper:
				display.WriteRune('▀')
			case lower:
				display.WriteRune('▄')
			default:
				display.WriteByte(' ')
			}
		}
		display.WriteString("\x1b[0m\n")
	}
	_, err = fmt.Fprint(os.Stdout, display.String())
	return err
}

func run(ctx context.Context, cfg config) error {
	logEvent("gateway_starting")
	store, err := openDeviceStore(ctx, cfg.authDir)
	if err != nil {
		return fmt.Errorf("WhatsApp store: %w", err)
	}
	defer store.Close()
	device, err := store.GetFirstDevice(ctx)
	if err != nil {
		return err
	}
	client := whatsmeow.NewClient(device, nil)
	client.InitialAutoReconnect = device.ID != nil
	backend := newBackend(cfg.endpoint, cfg.token, cfg.model, cfg.prompt, 30*time.Second)
	transport := backendTransport(os.Getenv("ALLOW_PRIVATE_BACKEND") == "true")
	defer transport.CloseIdleConnections()
	backend.client.Transport = transport
	gateway := newGateway(client, backend, cfg.rate)
	gateway.allowedUsers = cfg.allowedUsers
	var ready atomic.Bool
	var server *http.Server
	defer func() {
		if server != nil {
			_ = server.Close()
		}
	}()
	workerCtx, cancelWorkers := context.WithCancel(context.WithoutCancel(ctx))
	workersDone := gateway.startWorkers(workerCtx)
	defer func() {
		gateway.stopAccepting()
		logEvent("gateway_shutdown_started", "pending", gateway.pending.Load())
		if ctx.Err() != nil && ready.Load() {
			timer := time.NewTimer(shutdownDrainTimeout)
			defer timer.Stop()
			select {
			case <-workersDone:
			case <-timer.C:
				logEvent("gateway_shutdown_drain_timeout", "pending", gateway.pending.Load())
			}
		}
		cancelWorkers()
		client.Disconnect()
		<-workersDone
		logEvent("gateway_shutdown_completed")
	}()

	life := make(chan string, 16)
	handlerID := client.AddEventHandler(func(event any) {
		switch value := event.(type) {
		case *events.Message:
			if ready.Load() && !gateway.stopping.Load() && ctx.Err() == nil {
				gateway.enqueue(ctx, value)
			}
			return
		case *events.Connected:
			ready.Store(true)
			logEvent("gateway_ready")
		case *events.Disconnected, *events.KeepAliveTimeout:
			ready.Store(false)
			logEvent("gateway_disconnected")
		case *events.KeepAliveRestored:
			ready.Store(client.IsLoggedIn())
		case *events.LoggedOut, *events.StreamReplaced, *events.ClientOutdated, *events.ConnectFailure:
			ready.Store(false)
			select {
			case life <- "terminal":
			default:
			}
		}
	})
	defer client.RemoveEventHandler(handlerID)

	listener, err := net.Listen("tcp", net.JoinHostPort(cfg.host, cfg.port))
	if err != nil {
		return err
	}
	server = &http.Server{Handler: healthHandler(&ready, gateway, backend), ReadHeaderTimeout: 5 * time.Second}
	serverError := make(chan error, 2)
	go func() { serverError <- server.Serve(listener) }()
	logEvent("health_server_ready", "port", cfg.port)

	if cfg.sendToken != "" {
		sendListener, err := net.Listen("tcp", net.JoinHostPort("0.0.0.0", cfg.sendPort))
		if err != nil {
			return fmt.Errorf("WhatsApp send listener: %w", err)
		}
		sendServer := &http.Server{
			Handler: newSendHandler(cfg.sendToken, cfg.allowedUsers, func() bool {
				return ctx.Err() == nil && ready.Load() && !gateway.stopping.Load()
			}, gateway.sendText),
			ReadHeaderTimeout: 3 * time.Second,
			ReadTimeout:       5 * time.Second,
			WriteTimeout:      15 * time.Second,
			IdleTimeout:       30 * time.Second,
			MaxHeaderBytes:    8 * 1024,
		}
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), sendTimeout+time.Second)
			defer cancel()
			if sendServer.Shutdown(shutdownCtx) != nil {
				_ = sendServer.Close()
			}
		}()
		go func() { serverError <- sendServer.Serve(sendListener) }()
		logEvent("send_server_ready", "port", cfg.sendPort)
	}

	var qrUpdates <-chan whatsmeow.QRChannelItem
	if device.ID == nil {
		qrUpdates, err = client.GetQRChannel(ctx)
		if err != nil {
			return err
		}
	}
	if err := client.ConnectContext(ctx); err != nil {
		return errors.New("WhatsApp initial connection failed")
	}
	var offlineSince time.Time
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-serverError:
			return err
		case <-life:
			return errors.New("WhatsApp session ended or client was rejected; check the linked device")
		case update, open := <-qrUpdates:
			if !open {
				qrUpdates = nil
			} else if update.Event == whatsmeow.QRChannelEventCode {
				logEvent("gateway_pairing_qr")
				if err := showQR(update.Code); err != nil {
					return errors.New("could not display pairing QR")
				}
			} else if update.Event != "success" {
				return fmt.Errorf("WhatsApp pairing status: %s", update.Event)
			}
		case now := <-tick.C:
			if ready.Load() || qrUpdates != nil {
				offlineSince = time.Time{}
			} else if offlineSince.IsZero() {
				offlineSince = now
			} else if now.Sub(offlineSince) >= cfg.disconnectTimeout {
				logEvent("gateway_disconnect_restart_requested", "delay_ms", cfg.disconnectTimeout.Milliseconds())
				return errors.New("WhatsApp disconnected beyond restart deadline")
			}
		}
	}
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, attr slog.Attr) slog.Attr {
			if len(groups) == 0 && attr.Key == slog.TimeKey {
				attr.Key = "timestamp"
			}
			return attr
		},
	})))
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		client := &http.Client{Timeout: 3 * time.Second}
		res, err := client.Get("http://127.0.0.1:" + envOr("PORT", "13001") + "/healthz")
		if err != nil {
			os.Exit(1)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		return
	}
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		logEvent("gateway_start_failed", "error", "invalid .env file")
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := readConfig()
	if err == nil {
		err = run(ctx, cfg)
	}
	if err != nil {
		logEvent("gateway_runtime_failed", "error", err.Error())
		os.Exit(1)
	}
}
