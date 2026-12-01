package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/imprun/worker-platform/internal/workerapps"
	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

type workerProductionConfig struct {
	Scope       workerapps.ProjectScope     `json:"scope"`
	Target      workerapps.ProductionTarget `json:"target"`
	TLSCertFile string                      `json:"tlsCertFile"`
	TLSKeyFile  string                      `json:"tlsKeyFile"`
}

func validateProductionListener(configFile, tokenFile, address, jobAddress string) error {
	if configFile == "" && tokenFile == "" && address == "" {
		return nil
	}
	if configFile == "" || tokenFile == "" || address == "" {
		return errors.New("Worker production releases require config, service token and private listen address")
	}
	_, jobPort, err := net.SplitHostPort(jobAddress)
	if err != nil {
		return errors.New("Worker production releases require a distinct numeric Job listener port")
	}
	_, privatePort, err := net.SplitHostPort(address)
	if err != nil {
		return errors.New("invalid Worker production listener address")
	}
	job, errJob := strconv.ParseUint(jobPort, 10, 16)
	private, errPrivate := strconv.ParseUint(privatePort, 10, 16)
	if errJob != nil || errPrivate != nil || job == 0 || private == 0 || private == job {
		return errors.New("Worker production releases require a distinct private listener port")
	}
	return nil
}

func readWorkerProductionConfig(data []byte, developmentNamespace string) (workerProductionConfig, error) {
	var config workerProductionConfig
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil || decoder.Decode(new(any)) != io.EOF {
		return workerProductionConfig{}, errors.New("invalid Worker production release configuration")
	}
	if config.Scope.OrganizationID == "" || config.Scope.ProjectID == "" ||
		config.Target.Namespace == "" || config.Target.Namespace == developmentNamespace ||
		config.TLSCertFile == "" || config.TLSKeyFile == "" {
		return workerProductionConfig{}, errors.New("Worker production releases require an explicit scope, separate namespace and TLS identity")
	}
	return config, nil
}

func openWorkerProduction(ctx context.Context, configFile, dsnFile, namespace, address, token string) (*http.Server, *workerapps.ProductionReleaseService, func(), error) {
	data, err := os.ReadFile(configFile)
	if err != nil {
		return nil, nil, nil, errors.New("read Worker production release configuration")
	}
	config, err := readWorkerProductionConfig(data, namespace)
	if err != nil {
		return nil, nil, nil, err
	}
	identity, err := tls.LoadX509KeyPair(config.TLSCertFile, config.TLSKeyFile)
	if err != nil {
		return nil, nil, nil, errors.New("load Worker production release listener TLS identity")
	}
	kubeConfig, err := rest.InClusterConfig()
	if err != nil {
		return nil, nil, nil, errors.New("configure Worker production release Kubernetes identity")
	}
	kube, err := dynamic.NewForConfig(kubeConfig)
	if err != nil {
		return nil, nil, nil, errors.New("open Worker production release Kubernetes client")
	}
	dsn, err := os.ReadFile(dsnFile)
	if err != nil {
		return nil, nil, nil, errors.New("read Worker production release PostgreSQL configuration")
	}
	pool, err := pgxpool.New(ctx, strings.TrimSpace(string(dsn)))
	if err != nil {
		return nil, nil, nil, errors.New("open Worker production release PostgreSQL pool")
	}
	service, err := workerapps.NewProductionReleaseService(ctx, pool, kube, config.Scope, config.Target)
	if err != nil {
		pool.Close()
		return nil, nil, nil, err
	}
	server := runHTTPServer(address, workerapps.ProductionReleaseHandler(service, token))
	server.TLSConfig = &tls.Config{
		MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{identity},
	}
	return server, service, pool.Close, nil
}
