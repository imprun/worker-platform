package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/imprun/worker-platform/internal/jobs"
	"github.com/imprun/worker-platform/internal/workerapps"
	"github.com/jackc/pgx/v5/pgxpool"
)

func migrateDatabases(ctx context.Context, jobsDSN, appsDSN string) error {
	if jobsDSN == "" && appsDSN == "" {
		return errors.New("database migrate mode requires a Job or Worker Apps DSN file")
	}
	if jobsDSN != "" {
		migration, cancel := context.WithTimeout(ctx, time.Minute)
		err := jobs.MigrateFile(migration, jobsDSN)
		cancel()
		if err != nil {
			return err
		}
	}
	if appsDSN != "" {
		migration, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		pool, err := openWorkerAppsPool(migration, appsDSN)
		if err != nil {
			return err
		}
		defer pool.Close()
		if err := workerapps.ProvisionRestricted(migration, pool); err != nil {
			return errors.New("provision Worker Apps PostgreSQL schema and retirement guard")
		}
	}
	return nil
}

func openWorkerAppsPool(ctx context.Context, dsnFile string) (*pgxpool.Pool, error) {
	data, err := os.ReadFile(dsnFile)
	if err != nil || strings.TrimSpace(string(data)) == "" {
		return nil, errors.New("read nonempty Worker Apps PostgreSQL DSN file")
	}
	pool, err := pgxpool.New(ctx, strings.TrimSpace(string(data)))
	if err != nil {
		return nil, errors.New("configure Worker Apps PostgreSQL pool")
	}
	return pool, nil
}

func checkRuntimeLogins(ctx context.Context, jobsStore *jobs.Store, appsPool *pgxpool.Pool) error {
	jobLogin, err := jobsStore.RuntimeLogin(ctx)
	if err != nil {
		return errors.New("verify restricted Job PostgreSQL login")
	}
	var appLogin string
	if err := appsPool.QueryRow(ctx, "SELECT session_user::text").Scan(&appLogin); err != nil {
		return errors.New("verify restricted Worker Apps PostgreSQL login")
	}
	if jobLogin == appLogin {
		return errors.New("restricted Job and Worker Apps databases require distinct logins")
	}
	return nil
}
