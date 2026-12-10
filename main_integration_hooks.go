package main

import "github.com/jackc/pgx/v5/pgxpool"

// triggerBoth returns a hook that runs a and then b, for an integration whose
// pulled edits go on to two others.
func triggerBoth(a, b func(pool *pgxpool.Pool)) func(pool *pgxpool.Pool) {
	return func(pool *pgxpool.Pool) {
		a(pool)
		b(pool)
	}
}
