package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"settlement/fixtures"
	"settlement/harness"
	"settlement/service"
)

// sqlOnly runs the same four requests against a single database.
// One trusted operator moves both assets in the approval transaction.
// This benchmark skips signatures and the external ledger, so there
// is no pending transfer to recover after a crash.
type sqlOnly struct{ pool *pgxpool.Pool }

const sqlOnlySchema = `
CREATE TABLE deals (id bigserial PRIMARY KEY, key text UNIQUE NOT NULL, invoice text NOT NULL, buyer text NOT NULL,
	seller text NOT NULL, cents bigint NOT NULL CHECK (cents > 0), buyer_ok boolean NOT NULL DEFAULT false,
	seller_ok boolean NOT NULL DEFAULT false, settled boolean NOT NULL DEFAULT false);
CREATE TABLE holdings (owner text, asset text, units bigint NOT NULL CHECK (units >= 0), PRIMARY KEY (owner, asset));
CREATE TABLE lines (deal bigint REFERENCES deals, line_no int, owner text NOT NULL, asset text NOT NULL, units bigint NOT NULL, PRIMARY KEY (deal, line_no));`

func (s sqlOnly) handler() http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, id string, err error) {
		if err != nil {
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": err.Error()}})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"id": id})
	}
	mux.HandleFunc("POST /instructions", func(w http.ResponseWriter, r *http.Request) {
		var d harness.Draft
		var id int64
		err := json.NewDecoder(r.Body).Decode(&d)
		if err == nil {
			var cents int64
			if cents, err = service.ParseCents(d.CashCents); err == nil {
				err = s.pool.QueryRow(r.Context(), `INSERT INTO deals (key, invoice, buyer, seller, cents) VALUES ($1,$2,$3,$4,$5) RETURNING id`,
					r.Header.Get("Idempotency-Key"), d.Invoice, d.Buyer, d.Seller, cents).Scan(&id)
			}
		}
		reply(w, fmt.Sprint(id), err)
	})
	mux.HandleFunc("POST /instructions/{id}/consents", func(w http.ResponseWriter, r *http.Request) {
		tag, err := s.pool.Exec(r.Context(), `UPDATE deals SET buyer_ok = buyer_ok OR NOT seller_ok AND NOT buyer_ok, seller_ok = seller_ok OR buyer_ok WHERE id=$1::text::bigint`, r.PathValue("id"))
		if err == nil && tag.RowsAffected() != 1 {
			err = errors.New("no such deal")
		}
		reply(w, r.PathValue("id"), err)
	})
	mux.HandleFunc("POST /instructions/{id}/approval", func(w http.ResponseWriter, r *http.Request) {
		reply(w, r.PathValue("id"), s.approve(r.Context(), r.PathValue("id")))
	})
	return mux
}

func (s sqlOnly) approve(ctx context.Context, id string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var buyer, seller, invoice string
		var cents int64
		if err := tx.QueryRow(ctx, `UPDATE deals SET settled=true WHERE id=$1::text::bigint AND buyer_ok AND seller_ok AND NOT settled
			RETURNING buyer, seller, invoice, cents`, id).Scan(&buyer, &seller, &invoice, &cents); err != nil {
			return err
		}
		for n, m := range []service.Move{{Owner: buyer, Asset: "CASH", Units: -cents}, {Owner: seller, Asset: "CASH", Units: cents},
			{Owner: seller, Asset: invoice, Units: -1}, {Owner: buyer, Asset: invoice, Units: 1}} {
			// Lock the buyer's cash first to keep the lock order consistent.
			sql := `UPDATE holdings SET units=units+$3 WHERE owner=$1 AND asset=$2`
			if m.Units > 0 {
				sql = `INSERT INTO holdings VALUES ($1,$2,$3) ON CONFLICT (owner, asset) DO UPDATE SET units=holdings.units+$3`
			}
			tag, err := tx.Exec(ctx, sql, m.Owner, m.Asset, m.Units)
			if err != nil {
				return err
			}
			if tag.RowsAffected() != 1 {
				return fmt.Errorf("%s does not hold %s", m.Owner, m.Asset)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO lines VALUES ($1::text::bigint,$2,$3,$4,$5)`, id, n+1, m.Owner, m.Asset, m.Units); err != nil {
				return err
			}
		}
		return nil
	})
}

func sqlOnlyRun(ctx context.Context, pg *harness.Postgres, n, clients int) (result, error) {
	r := result{Variant: "sql-only", Invoices: n, Clients: clients}
	dsn, err := pg.NewDB(ctx)
	if err != nil {
		return r, err
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return r, err
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, sqlOnlySchema); err != nil {
		return r, err
	}
	if _, err := pool.Exec(ctx, `INSERT INTO holdings VALUES ('B','CASH',$1), ('S','CASH',0)`, int64(n)*priceCents); err != nil {
		return r, err
	}
	for i := range n {
		if _, err := pool.Exec(ctx, `INSERT INTO holdings VALUES ('S',$1,1)`, fixtures.InvoiceName(int64(1001+i))); err != nil {
			return r, err
		}
	}
	srv := httptest.NewServer(sqlOnly{pool}.handler())
	defer srv.Close()
	s := &stats{}
	r.Seconds = each(n, clients, func(i int) { workflow(ctx, harness.Remote(srv.URL), s, i) }).Seconds()
	r.APIp50ms, r.APIp95ms, r.APICalls, r.Errors = quantile(s.calls, .5), quantile(s.calls, .95), len(s.calls), s.errs
	var settled int
	if err := pool.QueryRow(ctx, `SELECT count(*), (SELECT count(*) FROM holdings WHERE owner='S' AND asset='CASH' AND units<>$1)
		FROM deals WHERE settled`, int64(n)*priceCents).Scan(&settled, &r.Unmatched); err != nil {
		return r, err
	}
	if settled != n {
		return r, fmt.Errorf("sql-only settled %d of %d: %v", settled, n, s.errs)
	}
	return r, nil
}
