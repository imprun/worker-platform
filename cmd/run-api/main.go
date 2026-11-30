package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/imprun/worker-platform/internal/jobs"
	"k8s.io/client-go/dynamic"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("run-api", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	return runWithArgs(ctx, os.Args[1:], newWorkerKubeClient)
}

func runWithArgs(ctx context.Context, args []string, kubeClient func() (dynamic.Interface, error)) error {
	flags := flag.NewFlagSet("run-api", flag.ContinueOnError)
	namespace := flags.String("namespace", os.Getenv("POD_NAMESPACE"), "namespace of the Job API")
	address := flags.String("job-listen", ":8084", "address of the Job HTTP API")
	dsnFile := flags.String("job-dsn-file", "", "file containing the Job PostgreSQL DSN")
	tokenFile := flags.String("job-token-file", "", "file containing the namespace Job bearer token")
	siteKeyFile := flags.String("job-site-key-file", "", "base64 file containing a 32-byte site session encryption key")
	providerFile := flags.String("job-reauth-token-file", "", "file containing the private site authentication provider bearer token")
	appsFile := flags.String("worker-app-config-file", "", "워커 앱 프로젝트·개발 라우팅 설정 JSON 파일")
	appsDSN := flags.String("worker-app-dsn-file", "", "file containing the Worker Apps PostgreSQL DSN in migrate or restricted mode")
	mode := flags.String("database-mode", "legacy", "database startup mode: legacy, migrate, or restricted")
	productionFile := flags.String("worker-production-config-file", "", "Worker production release target configuration JSON file")
	productionTokenFile := flags.String("worker-production-token-file", "", "file containing the private Worker production service bearer token")
	productionAddress := flags.String("worker-production-listen", "", "separate private HTTPS address for Worker production releases")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	switch *mode {
	case "legacy":
		if *appsDSN != "" {
			return errors.New("legacy mode uses -job-dsn-file for Worker Apps and Production releases")
		}
	case "migrate", "restricted":
		if *productionFile != "" || *productionTokenFile != "" || *productionAddress != "" {
			return errors.New("database migrate and restricted modes do not start the Production release listener")
		}
	default:
		return errors.New("database mode must be legacy, migrate, or restricted")
	}
	if *mode == "migrate" {
		if *appsFile != "" {
			return errors.New("database migrate mode takes DSN files without a Worker Apps service configuration")
		}
		return migrateDatabases(ctx, *dsnFile, *appsDSN)
	}
	restricted := *mode == "restricted"
	if restricted && *appsFile != "" && *appsDSN == "" {
		return errors.New("restricted Worker Apps mode requires -worker-app-dsn-file")
	}
	if *appsDSN != "" && *appsFile == "" {
		return errors.New("-worker-app-dsn-file requires -worker-app-config-file for serving")
	}
	if *namespace == "" || *address == "" || *dsnFile == "" || *tokenFile == "" {
		return errors.New("Run API requires -namespace, -job-listen, -job-dsn-file and -job-token-file")
	}
	if (*siteKeyFile == "") != (*providerFile == "") {
		return errors.New("site sessions require -job-site-key-file and -job-reauth-token-file")
	}
	if err := validateProductionListener(*productionFile, *productionTokenFile, *productionAddress, *address); err != nil {
		return err
	}
	token, err := readBearer(*tokenFile)
	if err != nil {
		return err
	}
	var providerToken string
	if *providerFile != "" {
		providerToken, err = readBearer(*providerFile)
		if err != nil {
			return err
		}
		if providerToken == token {
			return errors.New("Job and reauthentication provider tokens must be distinct")
		}
	}
	init, cancel := context.WithTimeout(ctx, 15*time.Second)
	openJobs := jobs.OpenFiles
	if restricted {
		openJobs = jobs.OpenPreparedFiles
	}
	store, err := openJobs(init, *namespace, *dsnFile, *siteKeyFile)
	cancel()
	if err != nil {
		return err
	}
	defer store.Close()

	mux := http.NewServeMux()
	mux.Handle("/", jobs.Handler(store, token, providerToken))
	var checkApps func(context.Context) error
	if *appsFile != "" {
		appDSNFile := *appsDSN
		if appDSNFile == "" {
			appDSNFile = *dsnFile
		}
		init, cancel := context.WithTimeout(ctx, 15*time.Second)
		handler, appsPool, err := openWorkerApps(init, *appsFile, appDSNFile, *namespace, restricted, kubeClient)
		if err == nil && restricted {
			err = checkRuntimeLogins(init, store, appsPool)
		}
		cancel()
		if err != nil {
			if appsPool != nil {
				appsPool.Close()
			}
			return err
		}
		defer appsPool.Close()
		if restricted {
			checkApps = appsPool.Ping
		}
		mux.Handle("/projects/", handler)
	}

	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		probe, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if store.Ping(probe) != nil || checkApps != nil && checkApps(probe) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	server := runHTTPServer(*address, mux)
	servers := []*http.Server{server}
	done := make(chan error, 2)
	if *productionFile != "" {
		productionToken, err := readBearer(*productionTokenFile)
		if err != nil {
			return err
		}
		if productionToken == token || productionToken == providerToken {
			return errors.New("Worker production service token must differ from Job and reauthentication tokens")
		}
		init, cancel := context.WithTimeout(ctx, 15*time.Second)
		private, production, closeProduction, err := openWorkerProduction(init, *productionFile, *dsnFile, *namespace, *productionAddress, productionToken)
		cancel()
		if err != nil {
			return err
		}
		defer closeProduction()
		listen := net.ListenConfig{}
		socket, err := listen.Listen(ctx, "tcp", *productionAddress)
		if err != nil {
			return err
		}
		defer socket.Close()
		reconcile, stopReconcile := context.WithCancel(ctx)
		reconciled := make(chan struct{})
		go func() {
			defer close(reconciled)
			production.Run(reconcile)
		}()
		defer func() {
			stopReconcile()
			<-reconciled
		}()
		servers = append(servers, private)
		go func() { done <- private.ServeTLS(socket, "", "") }()
	}
	go func() { done <- server.ListenAndServe() }()
	var listenerErr error
	select {
	case listenerErr = <-done:
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, listener := range servers {
		if err := listener.Shutdown(shutdown); err != nil {
			listenerErr = errors.Join(listenerErr, err, listener.Close())
		}
	}
	return listenerErr
}

func runHTTPServer(address string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              address,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
}

func readBearer(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", errors.New("read bearer token file")
	}
	token := strings.TrimSpace(string(data))
	if len(token) < 32 || strings.ContainsAny(token, " \t\r\n") {
		return "", errors.New("invalid bearer token")
	}
	return token, nil
}
