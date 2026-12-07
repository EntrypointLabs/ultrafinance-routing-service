// Package idempotency keeps the Idempotency-Key store for write routes and caps how many live keys one caller holds.
//
// # How it works
//
// New returns the kit's Postgres key store on the idempotency_key table in
// routing's own database, created by its migrations, so every replica sees the same keys and Postgres is their source of
// truth; Redis is not involved, so the keys keep working while the business
// Redis is down. Each row names its caller, and a caller already holding the
// cap of live keys is refused a new one with ErrCallerFull (the kit middleware
// answers 503) by a plain count of its rows, while its replays still pass. A
// key counts while its claim lock runs, for the full retry window once its
// answer is stored, and not at all once it is released. Scope puts the caller
// in the request context before the kit's middleware runs, because the store
// only sees that context.
package idempotency
