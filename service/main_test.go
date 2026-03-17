package service_test

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"

	"settlement/fixtures"
	"settlement/harness"
	"settlement/reference"
	"settlement/service"
)

var (
	ctx = context.Background()
	pg  *harness.Postgres
)

func TestMain(m *testing.M) {
	var err error
	if pg, err = harness.StartPostgres(false); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	pg.Stop()
	os.Exit(code)
}

func ok(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eq[T comparable](t testing.TB, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func newLab(t testing.TB, extra int, failpoint string) *harness.Lab {
	t.Helper()
	l, err := harness.NewLab(ctx, pg, extra, 0)
	ok(t, err)
	t.Cleanup(l.Close)
	ok(t, l.StartService(failpoint))
	return l
}

func newScripted(t testing.TB) *harness.Scripted {
	t.Helper()
	x, err := harness.NewScripted(ctx, pg)
	ok(t, err)
	t.Cleanup(x.Close)
	return x
}

func count(t testing.TB, l *harness.Lab, sql string, args ...any) (n int) {
	t.Helper()
	ok(t, l.Pool.QueryRow(ctx, `SELECT count(*) FROM `+sql, args...).Scan(&n))
	return n
}

// submit authorizes SET-042 and waits for the service to submit it.
func submit(t testing.TB, l *harness.Lab) string {
	t.Helper()
	id, err := l.Authorize(ctx, "demo-42", harness.SET042())
	ok(t, err)
	eq(t, "first id", id, "SET-042")
	_, err = l.AwaitState(ctx, id, "submitted")
	ok(t, err)
	return id
}

func settleSubmitted(t testing.TB, l *harness.Lab, id string) uint64 {
	t.Helper()
	h, err := l.MineAndAccept(ctx)
	ok(t, err)
	_, err = l.AwaitState(ctx, id, "settled")
	ok(t, err)
	return h
}

func scenario(t testing.TB) fixtures.Scenario {
	t.Helper()
	for _, s := range fixtures.Scenarios() {
		if s.Test == t.Name() {
			return s
		}
	}
	t.Fatalf("no scenario for %s", t.Name())
	panic("unreachable")
}

// checkFinal compares the report at one accepted height with the
// hand-calculated totals and the reference model's results for the same
// events. The report also checks the balances on chain.
func checkFinal(t testing.TB, l *harness.Lab, height uint64) service.Report {
	t.Helper()
	s := scenario(t)
	rep, err := l.Report(ctx, "O", height)
	ok(t, err)
	if !rep.Balanced || rep.Differences != 0 {
		t.Errorf("report is not clean: %+v", rep)
	}
	eq(t, "journal entries", rep.LedgerSettled, len(s.Accepted))
	eq(t, "journal lines", count(t, l, "journal_lines"), 4*len(s.Accepted))

	model, err := reference.NewLedger(l.Deployment.Cash, l.Deployment.Invoices)
	ok(t, err)
	for _, m := range acceptedMovements(t, l) {
		ok(t, model.Apply(m))
	}
	holder := map[string]string{}
	for _, r := range rep.Rows {
		eq(t, "difference of "+r.Owner+" "+r.Asset, r.Difference, "0")
		if r.Asset != "CASH" {
			if r.Observed == "1" {
				holder[r.Asset] = r.Owner
			}
			continue
		}
		eq(t, "observed cash of "+r.Owner, r.Observed, s.Cash[r.Owner])
		eq(t, "expected cash of "+r.Owner, r.Expected, s.Cash[r.Owner])
		eq(t, "model cash of "+r.Owner, model.Cash[r.Owner].String(), s.Cash[r.Owner])
	}
	for inv, owner := range s.Invoices {
		eq(t, "holder of "+inv, holder[inv], owner)
		eq(t, "model holder of "+inv, model.Invoice[inv], owner)
	}
	return rep
}

// acceptedMovements reads events directly so we can check the journal independently.
func acceptedMovements(t testing.TB, l *harness.Lab) []reference.Movement {
	t.Helper()
	names := map[string]string{}
	for _, a := range fixtures.Load().Actors {
		names[a.Address().Hex()] = a.Alias
	}
	rows, err := l.Pool.Query(ctx, `SELECT e.settlement_id, encode(e.buyer,'hex'), encode(e.seller,'hex'), e.invoice_id::text, e.cash_cents::text
		FROM events e JOIN blocks b ON b.hash=e.block_hash WHERE b.status='accepted' AND e.kind='settled' ORDER BY b.height, e.log_index`)
	ok(t, err)
	defer rows.Close()
	var out []reference.Movement
	for rows.Next() {
		var id, buyer, seller, inv, cents string
		ok(t, rows.Scan(&id, &buyer, &seller, &inv, &cents))
		n, _ := new(big.Int).SetString(inv, 10)
		c, _ := new(big.Int).SetString(cents, 10)
		out = append(out, reference.Movement{ID: id, Buyer: names[common.HexToAddress(buyer).Hex()], Seller: names[common.HexToAddress(seller).Hex()],
			Invoice: fixtures.InvoiceName(n.Int64()), Cents: c})
	}
	ok(t, rows.Err())
	return out
}

const (
	created   = http.StatusCreated
	okStatus  = http.StatusOK
	forbidden = http.StatusForbidden
	conflict  = http.StatusConflict
)

type historyRow = service.HistoryView

// dump puts all settlement records in a stable order. Skip local timestamps
// so a replay can match the original even when it runs later.
func dump(t testing.TB, dsn string) string {
	t.Helper()
	c, err := pgx.Connect(ctx, dsn)
	ok(t, err)
	defer c.Close(ctx)
	out := ""
	for _, q := range []string{
		`SELECT id, state, reason, encode(terms_hash,'hex') FROM instructions ORDER BY id`,
		`SELECT instruction_id, action, status, encode(tx_hash,'hex') FROM attempts ORDER BY nonce`,
		`SELECT height, encode(hash,'hex'), status FROM blocks WHERE status='accepted' ORDER BY height`,
		`SELECT encode(block_hash,'hex'), log_index, kind, settlement_id FROM events ORDER BY 1, 2`,
		`SELECT settlement_id, height, encode(tx_hash,'hex'), log_index FROM journal_entries ORDER BY 1`,
		`SELECT settlement_id, line_no, owner, asset, units FROM journal_lines ORDER BY 1, 2`,
	} {
		var s *string
		ok(t, c.QueryRow(ctx, `SELECT string_agg(x::text, ' ') FROM (`+q+`) x`).Scan(&s))
		if s != nil {
			out += *s + "\n"
		}
	}
	return out
}
