// Package migrations carries the SQL files that create the routing service's
// own database tables, built into the program so it needs no files on disk.
//
// # How it works
//
// Every .sql file in this directory is embedded at build time. New returns
// them as a list that the bun migrator applies in file name order and
// remembers, so each file runs once per database. This package never connects
// to a database itself: the "migrate" command in cmd/routing and the test
// helper in internal/testdb do that and pass the list to the migrator.
//
// A file must be named <14 digit timestamp>_<name>.up.sql. To change the
// schema, add a new file; never edit one that has already been applied.
//
// These tables live in the routing service's own database, never in the
// business database the wallet and vendoring services share. The first file
// creates idempotency_key, which holds every Idempotency-Key, and
// limit_counter, which counts rate limits while the business Redis is down,
// with the same schema as the vendoring service's copies.
package migrations
