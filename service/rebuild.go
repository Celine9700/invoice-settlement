package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Rebuild fills an empty database with opening balances and the workflow
// records that only the source database has. It then replays accepted
// blocks in batches of the requested size. The source stays read-only.
func Rebuild(ctx context.Context, from *pgxpool.Pool, to *Service, batch int) error {
	if batch < 1 {
		return fmt.Errorf("batch size %d", batch)
	}
	to.batch = batch
	err := pgx.BeginTxFunc(ctx, from, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(src pgx.Tx) error {
		return pgx.BeginFunc(ctx, to.pool, func(dst pgx.Tx) error {
			var n int
			if err := dst.QueryRow(ctx, `SELECT (SELECT count(*) FROM instructions) + (SELECT count(*) FROM blocks)`).Scan(&n); err != nil {
				return err
			}
			if n != 0 {
				return fmt.Errorf("the target database is not empty")
			}
			// Reset settled instructions to checking until replay confirms each one.
			for _, c := range []struct{ table, cols, query string }{
				{"instructions", "id,institution,idempotency_key,requester,buyer,seller,invoice,cash_cents,expires_at,terms_hash,created_at,state,reason",
					`SELECT id,institution,idempotency_key,requester,buyer,seller,invoice,cash_cents,expires_at,terms_hash,created_at,
						CASE WHEN state IN ('settled','included','submitted') THEN 'checking' ELSE state END, reason FROM instructions`},
				{"decisions", "instruction_id,role,actor,decision,signature,decided_at", `SELECT instruction_id,role,actor,decision,signature,decided_at FROM decisions`},
				{"outbox", "instruction_id,action,released", `SELECT instruction_id,action,released FROM outbox`},
				{"attempts", "instruction_id,action,nonce,tx_hash,raw,created_at,status",
					`SELECT instruction_id,action,nonce,tx_hash,raw,created_at, CASE status WHEN 'reverted' THEN 'reverted' ELSE 'prepared' END FROM attempts`},
				{"history", "instruction_id,state,note,at", `SELECT instruction_id,state,note,at FROM history ORDER BY seq`},
			} {
				if err := copyRows(ctx, src, dst, c.table, c.cols, c.query); err != nil {
					return fmt.Errorf("copy %s: %w", c.table, err)
				}
			}
			var last int64
			var called bool
			if err := src.QueryRow(ctx, `SELECT last_value, is_called FROM settlement_seq`).Scan(&last, &called); err != nil {
				return err
			}
			_, err := dst.Exec(ctx, `SELECT setval('settlement_seq', $1, $2)`, last, called)
			return err
		})
	})
	if err != nil {
		return err
	}
	for _, step := range []func(context.Context) error{to.syncBlocks, to.accept, to.post} {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

func copyRows(ctx context.Context, src, dst pgx.Tx, table, cols, query string) error {
	rows, err := src.Query(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	_, err = dst.CopyFrom(ctx, pgx.Identifier{table}, strings.Split(cols, ","), rows)
	return err
}
