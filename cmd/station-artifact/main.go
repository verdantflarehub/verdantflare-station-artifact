package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/artifact"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/httpapi"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/registry"
	"github.com/verdantflarehub/verdantflare-station-artifact/internal/storage"
	"github.com/verdantflarehub/verdantflare-station-artifact/migrations"
	clientv3 "go.etcd.io/etcd/client/v3"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func run(ctx context.Context, args []string) error {
	if len(args) != 1 || (args[0] != "migrate" && args[0] != "serve") {
		return errors.New("usage: station-artifact migrate|serve")
	}
	dsn, store := os.Getenv("ARTIFACT_DATABASE_URL"), os.Getenv("ARTIFACT_STORE_ID")
	if dsn == "" || !artifact.ValidID(store) {
		return errors.New("ARTIFACT_DATABASE_URL and UUIDv7 ARTIFACT_STORE_ID are required")
	}
	startup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	db, err := pgxpool.New(startup, dsn)
	if err != nil {
		return errors.New("invalid Artifact database configuration")
	}
	defer db.Close()
	if err = db.Ping(startup); err != nil {
		return errors.New("Artifact database unavailable")
	}
	if args[0] == "migrate" {
		if err = migrations.Apply(startup, db, store); err != nil {
			return errors.New("Artifact migration failed; check database, migration history and store identity")
		}
		return nil
	}
	token := os.Getenv("ARTIFACT_SERVICE_TOKEN")
	if len(token) < 32 || strings.ContainsAny(token, " \t\r\n") {
		return errors.New("valid internal Artifact credential required")
	}
	maxSize := int64(1 << 30)
	if raw := os.Getenv("ARTIFACT_MAX_CONTENT_BYTES"); raw != "" {
		maxSize, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || maxSize <= 0 || maxSize > 1<<50 {
			return errors.New("invalid ARTIFACT_MAX_CONTENT_BYTES")
		}
	}
	if err = migrations.Check(startup, db, store); err != nil {
		return errors.New("Artifact migration/store check failed; run migrate explicitly with the correct identity")
	}
	blobs, err := newBackend(maxSize)
	if err != nil {
		return err
	}
	defer blobs.Close()
	if ready, ok := blobs.(storage.Readiness); ok {
		if err := ready.Ready(startup); err != nil {
			return errors.New("Artifact storage readiness check failed")
		}
	}
	service, err := artifact.New(startup, db, blobs, store, maxSize)
	if err != nil {
		return errors.New("Artifact service initialization failed")
	}
	handler, err := httpapi.New(service, token)
	if err != nil {
		return err
	}
	callers, err := httpapi.PhotoCallers(os.Getenv, token, time.Now().UTC())
	if err != nil {
		return err
	}
	if wmCaller, callerErr := httpapi.ParseWorldMCPCallerFromEnv(os.Getenv, token, time.Now().UTC()); callerErr != nil {
		return callerErr
	} else if wmCaller != nil {
		callers = append(callers, *wmCaller)
	}
	if caller, e := httpapi.ParsePhotoCraftSpecCallerFromEnv(os.Getenv, token, time.Now().UTC()); e != nil {
		return e
	} else if caller != nil {
		callers = append(callers, *caller)
	}
	if err := handler.WithScopedCallers(token, callers); err != nil {
		return err
	}
	addr := os.Getenv("ARTIFACT_LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8094"
	}
	certFile, keyFile := strings.TrimSpace(os.Getenv("ARTIFACT_TLS_CERT_FILE")), strings.TrimSpace(os.Getenv("ARTIFACT_TLS_KEY_FILE"))
	if (certFile == "") != (keyFile == "") {
		return errors.New("ARTIFACT_TLS_CERT_FILE and ARTIFACT_TLS_KEY_FILE must be provided together")
	}
	if certFile == "" && nonLoopbackListen(addr) {
		return errors.New("Artifact non-loopback listener requires TLS")
	}
	mcpAddr := os.Getenv("ARTIFACT_MCP_LISTEN_ADDR")
	if err = artifactListenerConfig(addr, mcpAddr, os.Getenv("ARTIFACT_MCP_ADVERTISE_URL"), os.Getenv("ETCD_ENDPOINTS"), certFile != ""); err != nil {
		return err
	}
	var tlsConfig *tls.Config
	if certFile != "" {
		pair, loadErr := tls.LoadX509KeyPair(certFile, keyFile)
		if loadErr != nil {
			return errors.New("invalid Artifact listener TLS configuration")
		}
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return errors.New("Artifact listener unavailable")
	}
	defer listener.Close()
	var mcpListener net.Listener
	if mcpAddr != "" {
		mcpListener, err = net.Listen("tcp", mcpAddr)
		if err != nil {
			return errors.New("Artifact MCP listener unavailable")
		}
		defer mcpListener.Close()
	}
	health := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","service":"station-artifact"}`))
	})
	server := &http.Server{Handler: artifactListenerHandler(handler, health, false, mcpAddr != ""), TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Minute, WriteTimeout: 30 * time.Minute, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	done := make(chan error, 2)
	serve := func(server *http.Server, listener net.Listener) {
		if certFile != "" {
			done <- server.ServeTLS(listener, "", "")
		} else {
			done <- server.Serve(listener)
		}
	}
	go serve(server, listener)
	defer server.Close()
	var mcpServer *http.Server
	if mcpListener != nil {
		mcpServer = &http.Server{Handler: artifactListenerHandler(handler, health, true, false), TLSConfig: tlsConfig, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 3 * time.Minute, WriteTimeout: 3 * time.Minute, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
		go serve(mcpServer, mcpListener)
		defer mcpServer.Close()
	}
	if address := os.Getenv("ARTIFACT_MCP_ADVERTISE_URL"); address != "" {
		u, e := url.Parse(address)
		if e != nil || u.Path != "/mcp" {
			return errors.New("invalid Artifact MCP advertised address")
		}
		endpoints := []string{}
		for _, ep := range strings.Split(os.Getenv("ETCD_ENDPOINTS"), ",") {
			if strings.TrimSpace(ep) != "" {
				endpoints = append(endpoints, strings.TrimSpace(ep))
			}
		}
		if len(endpoints) == 0 {
			return errors.New("ETCD_ENDPOINTS required for Artifact registration")
		}
		config, e := registryClientConfig(endpoints, os.Getenv)
		if e != nil {
			return e
		}
		cli, e := clientv3.New(config)
		if e != nil {
			return errors.New("invalid Artifact registry configuration")
		}
		defer cli.Close()
		u.Path = "/health"
		version := os.Getenv("ARTIFACT_SERVICE_VERSION")
		if version == "" {
			version = "0.3.10"
		}
		reg := registry.ServiceRegistration{Domain: "artifact", Endpoint: address, HealthEndpoint: u.String(), Version: version, Tools: []registry.ToolDefinition{}}
		for _, tool := range httpapi.MCPTools() {
			reg.Tools = append(reg.Tools, registry.ToolDefinition{Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema})
		}
		publication, e := registry.Register(ctx, cli, []registry.ServiceRegistration{reg})
		if e != nil {
			return e
		}
		defer publication.Close()
	}
	select {
	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return errors.New("Artifact HTTP server failed")
	case <-ctx.Done():
		shutdown, finish := context.WithTimeout(context.Background(), 15*time.Second)
		defer finish()
		if mcpServer != nil {
			if err := mcpServer.Shutdown(shutdown); err != nil {
				return errors.New("Artifact MCP shutdown deadline exceeded")
			}
		}
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
			return errors.New("Artifact shutdown deadline exceeded")
		}
		return nil
	}
}

func nonLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

func newBackend(maxSize int64) (storage.Backend, error) {
	kind := strings.ToLower(strings.TrimSpace(os.Getenv("ARTIFACT_STORAGE_BACKEND")))
	if kind == "" {
		kind = "s3"
	}
	switch kind {
	case "local":
		root := strings.TrimSpace(os.Getenv("ARTIFACT_CONTENT_ROOT"))
		if root == "" {
			return nil, errors.New("ARTIFACT_CONTENT_ROOT is required for local Artifact storage")
		}
		backend, err := storage.NewLocal(root, maxSize)
		if err != nil {
			return nil, errors.New("Artifact content root unavailable")
		}
		return backend, nil
	case "s3":
		endpoint, bucket := os.Getenv("ARTIFACT_S3_ENDPOINT"), os.Getenv("ARTIFACT_S3_BUCKET")
		access, secret := os.Getenv("ARTIFACT_S3_ACCESS_KEY"), os.Getenv("ARTIFACT_S3_SECRET_KEY")
		secure := true
		if raw := strings.TrimSpace(os.Getenv("ARTIFACT_S3_SECURE")); raw != "" {
			parsed, err := strconv.ParseBool(raw)
			if err != nil {
				return nil, errors.New("invalid ARTIFACT_S3_SECURE")
			}
			secure = parsed
		}
		backend, err := storage.NewS3(endpoint, bucket, access, secret, os.Getenv("ARTIFACT_S3_REGION"), secure, maxSize)
		if err != nil {
			return nil, errors.New("invalid Artifact S3 configuration")
		}
		return backend, nil
	default:
		return nil, errors.New("ARTIFACT_STORAGE_BACKEND must be local or s3")
	}
}
