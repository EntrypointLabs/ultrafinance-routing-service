// Package testdb is a test helper for a real Postgres. New reads POSTGRES_TEST_DSN (skipping the test when it is not
// set), creates a database with a random name, applies only the routing service's own migrations and drops the database
// when the test ends, so tests prove routing needs nothing from the business database.
package testdb

import (
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/EntrypointLabs/ultrafinance-kit/postgres"
	"github.com/uptrace/bun/migrate"

	"github.com/EntrypointLabs/ultrafinance-routing-service/migrations"
)

// dsnEnv names the environment variable holding the address of a Postgres 18 server tests may create databases on.
const dsnEnv = "POSTGRES_TEST_DSN"

// New creates a fresh database built only from routing's migrations for one test and drops it when the test ends; it skips without POSTGRES_TEST_DSN.
func New(t *testing.T) *postgres.DB {
	t.Helper()
	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Skip(dsnEnv + " not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse %s: %v", dsnEnv, err)
	}
	password, _ := u.User.Password()
	cfg := postgres.Config{
		Host:     u.Hostname(),
		Port:     u.Port(),
		User:     u.User.Username(),
		Password: password,
		Database: strings.TrimPrefix(u.Path, "/"),
		SSLMode:  u.Query().Get("sslmode"),
	}
	ctx := context.Background()
	root, err := postgres.New(ctx, cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	name := "routing_test_" + strings.ToLower(rand.Text())
	if _, err := root.ExecContext(ctx, "create database "+name); err != nil {
		t.Fatalf("create database: %v", err)
	}
	cfg.Database = name
	db, err := postgres.New(ctx, cfg)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		_, _ = root.ExecContext(ctx, "drop database "+name+" with (force)")
		_ = root.Close()
	})
	list, err := migrations.New()
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	migrator := migrate.NewMigrator(db.DB, list)
	if err := migrator.Init(ctx); err != nil {
		t.Fatalf("init migrations: %v", err)
	}
	if _, err := migrator.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}
