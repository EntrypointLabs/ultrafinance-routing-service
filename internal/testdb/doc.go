// Package testdb gives each test its own empty Postgres database built from
// the routing service's migrations alone.
//
// # How it works
//
// New reads POSTGRES_TEST_DSN, the address of a Postgres 18 server on which
// the test user may create databases. If the variable is not set the test is
// skipped, so the normal test run still passes on a machine with no database.
// Otherwise New creates a database with a random name, applies every
// migration from the routing migrations package and nothing else, and drops
// it when the test ends.
//
// The package is for tests only and must not be imported by service code.
package testdb
