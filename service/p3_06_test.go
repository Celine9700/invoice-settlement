package service_test

import (
	"context"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"settlement/chain"
	"settlement/fixtures"
	"settlement/harness"
	"settlement/service"
)

// Run each of the ten Settlement-spec.md cases on its own ledger, database
// and service process. Expected totals come from fixtures/scenarios.json.

func TestP3_06_S01_NormalExchange(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "")
	id := submit(t, l)
	b, err := l.Chain.Mine(ctx, 1)
	ok(t, err)
	_, err = l.AwaitState(ctx, id, "included")
	ok(t, err)
	eq(t, "journal before acceptance", count(t, l, "journal_entries"), 0)
	_, err = l.Chain.Accept(ctx, b.Height)
	ok(t, err)
	v, err := l.AwaitState(ctx, id, "settled")
	ok(t, err)
	var path []string
	for _, h := range v.History {
		if len(path) == 0 || path[len(path)-1] != h.State {
			path = append(path, h.State)
		}
	}
	if want := []string{"draft", "authorized", "submitted", "included", "settled"}; !slices.Equal(path, want) {
		t.Errorf("state path %v, want %v", path, want)
	}
	checkFinal(t, l, b.Height)
	rows, err := l.Pool.Query(ctx, `SELECT owner||' '||asset||' '||units FROM journal_lines ORDER BY line_no`)
	ok(t, err)
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var s string
		ok(t, rows.Scan(&s))
		lines = append(lines, s)
	}
	if want := []string{"B CASH -100000", "S CASH 100000", "S INV-07 -1", "B INV-07 1"}; !slices.Equal(lines, want) {
		t.Errorf("journal lines %v, want %v", lines, want)
	}
	// A historical query must still return the balances at that height.
	past, err := l.Report(ctx, "O", l.Deployment.Opening.Height)
	ok(t, err)
	eq(t, "opening report balanced", past.Balanced, true)
	for _, r := range past.Rows {
		if r.Owner == "B" && r.Asset == "CASH" {
			eq(t, "opening cash of B", r.Observed+" "+r.Expected, "125000 125000")
		}
	}
	// Both participants see their own side.
	for who, cash := range map[string]string{"B": "25000", "S": "100000"} {
		rep, err := l.Report(ctx, who, b.Height)
		ok(t, err)
		for _, r := range rep.Rows {
			eq(t, "owner shown to "+who, r.Owner, who)
			if r.Asset == "CASH" {
				eq(t, "cash shown to "+who, r.Observed, cash)
			}
		}
	}
}

func TestP3_06_S02_DuplicateDelivery(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "")
	ids := tenRetries(t, l)
	eq(t, "distinct ids", len(ids), 1)
	for _, who := range []string{"B", "S", "B", "S"} { // consents retried too
		code, _, err := l.Decide(ctx, who, "SET-042", "consents", "approve")
		ok(t, err)
		eq(t, "consent by "+who, code, okStatus)
	}
	for range 2 {
		code, _, err := l.Decide(ctx, "O", "SET-042", "approval", "approve")
		ok(t, err)
		eq(t, "approval", code, okStatus)
	}
	_, err := l.AwaitState(ctx, "SET-042", "submitted")
	ok(t, err)
	h := settleSubmitted(t, l, "SET-042")
	checkFinal(t, l, h)

	// Have the scripted reader deliver every event twice. One invoice is plenty.
	x := newScripted(t)
	id, err := x.Authorize(ctx, "demo-42", harness.SET042())
	ok(t, err)
	ok(t, x.Svc.Tick(ctx))
	rc, ev, err := x.Settled(id, harness.SET042())
	ok(t, err)
	x.Fix.Finalized = x.Fix.Add("a", []chain.Receipt{rc, rc}, ev, ev)
	for range 3 {
		ok(t, x.Svc.Tick(ctx))
	}
	eq(t, "events stored", count(t, x.Lab, "events"), 1)
	eq(t, "journal entries", count(t, x.Lab, "journal_entries"), 1)
	eq(t, "journal lines", count(t, x.Lab, "journal_lines"), 4)
	eq(t, "exceptions", count(t, x.Lab, "exceptions"), 0)
}

func tenRetries(t *testing.T, l *harness.Lab) map[string]int {
	t.Helper()
	var mu sync.Mutex
	var wg sync.WaitGroup
	ids, codes := map[string]int{}, map[int]int{}
	for range 10 {
		wg.Go(func() {
			var a harness.Answer
			code, err := l.Call(ctx, "R", "POST", "/instructions", "demo-42", harness.SET042(), &a)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			}
			ids[a.ID]++
			codes[code]++
		})
	}
	wg.Wait()
	eq(t, "created", codes[created], 1)
	eq(t, "replayed", codes[okStatus], 9)
	eq(t, "rows", count(t, l, "instructions"), 1)
	eq(t, "outbox rows", count(t, l, "outbox"), 1)
	eq(t, "id", ids["SET-042"], 10)
	return ids
}

func TestP3_06_S03_ChangedRequest(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "")
	id := submit(t, l)
	d := harness.SET042()
	d.CashCents = "99999"
	var a harness.Answer
	code, err := l.Call(ctx, "R", "POST", "/instructions", "demo-42", d, &a)
	ok(t, err)
	eq(t, "status", code, conflict)
	eq(t, "code", a.Error.Code, "key_reused")
	h := settleSubmitted(t, l, id)
	eq(t, "instructions", count(t, l, "instructions WHERE cash_cents=100000"), 1)
	checkFinal(t, l, h)
}

func TestP3_06_S04_SeparationOfDuties(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "")
	// Q is a requester and also holds the approver role.
	var a harness.Answer
	code, err := l.Call(ctx, "Q", "POST", "/instructions", "demo-42", harness.SET042(), &a)
	ok(t, err)
	eq(t, "draft", code, created)
	refuse := func(who, kind string, status int, reason string) {
		t.Helper()
		code, r, err := l.Decide(ctx, who, a.ID, kind, "approve")
		ok(t, err)
		if r.Error == nil {
			t.Fatalf("%s %s was accepted with status %d", who, kind, code)
		}
		eq(t, who+" "+kind, code, status)
		eq(t, who+" "+kind+" code", r.Error.Code, reason)
	}
	code, _, err = l.Decide(ctx, "B", a.ID, "consents", "approve")
	ok(t, err)
	eq(t, "buyer consents", code, okStatus)
	refuse("O", "approval", conflict, "consent_missing") // seller withholds
	code, _, err = l.Decide(ctx, "S", a.ID, "consents", "approve")
	ok(t, err)
	eq(t, "seller consents", code, okStatus)
	refuse("Q", "approval", forbidden, "separation_of_duties")
	refuse("B", "approval", forbidden, "forbidden")
	refuse("O", "consents", forbidden, "forbidden")

	h, err := l.MineAndAccept(ctx)
	ok(t, err)
	rep := checkFinal(t, l, h)
	eq(t, "height", rep.Height, h)
	eq(t, "attempts", count(t, l, "attempts"), 0)
	v, err := l.AwaitState(ctx, a.ID, "draft")
	ok(t, err)
	if !slices.Equal(v.Preview.MissingApprovals, []string{"approver"}) {
		t.Errorf("missing approvals %v", v.Preview.MissingApprovals)
	}
}

func TestP3_06_S05_InsufficientFundsOrExpiry(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "")
	d := harness.SET042()
	d.CashCents = "125001" // one cent more than B has
	id, err := l.Authorize(ctx, "too-much", d)
	ok(t, err)
	v, err := l.AwaitState(ctx, id, "failed")
	ok(t, err)
	eq(t, "reason", v.Reason, "InsufficientCash")
	l.Kill()

	// Pause a saved attempt until its deadline passes. When the transaction
	// finally lands, the contract must reject it.
	ok(t, l.StartService("before_broadcast"))
	id, err = l.Authorize(ctx, "too-late", harness.SET042())
	ok(t, err)
	ok(t, l.AwaitFailpoint("before_broadcast"))
	l.Kill()
	_, err = l.Chain.MineAt(ctx, 1893499200) // 12:00:00Z, the deadline itself
	ok(t, err)
	ok(t, l.StartService(""))
	_, err = l.AwaitState(ctx, id, "submitted")
	ok(t, err)
	h, err := l.MineAndAccept(ctx)
	ok(t, err)
	v, err = l.AwaitState(ctx, id, "failed")
	ok(t, err)
	eq(t, "reason", v.Reason, "Expired")
	eq(t, "attempt", v.Attempts[0].Status, "reverted")
	checkFinal(t, l, h)

	// A draft that is past its deadline cannot be created or approved.
	var a harness.Answer
	code, err := l.Call(ctx, "R", "POST", "/instructions", "later", harness.SET042(), &a)
	ok(t, err)
	eq(t, "draft after expiry", code, 422)
}

func TestP3_06_S06_ConcurrentSale(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "")
	first := submit(t, l)
	d := harness.SET042()
	d.Buyer, d.CashCents = "C", "150000"
	second, err := l.Authorize(ctx, "other-buyer", d)
	ok(t, err)
	_, err = l.AwaitState(ctx, second, "submitted") // both are now in the pool
	ok(t, err)
	h := settleSubmitted(t, l, first)
	v, err := l.AwaitState(ctx, second, "failed")
	ok(t, err)
	eq(t, "loser's reason", v.Reason, "NotInvoiceOwner")
	checkFinal(t, l, h)
}

func TestP3_06_S07_LostAcknowledgement(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "after_broadcast")
	id, err := l.Authorize(ctx, "demo-42", harness.SET042())
	ok(t, err)
	ok(t, l.AwaitFailpoint("after_broadcast"))
	l.Kill()
	eq(t, "acknowledged attempts", count(t, l, "attempts WHERE status<>'prepared'"), 0)
	eq(t, "stored attempts", count(t, l, "attempts"), 1)
	ok(t, l.StartService(""))
	v, err := l.AwaitState(ctx, id, "submitted")
	ok(t, err)
	var notes []string
	for _, h := range v.History[len(v.History)-2:] {
		notes = append(notes, h.State+": "+h.Note)
	}
	if want := []string{"checking: service restarted; outcome of the submission is unknown",
		"submitted: node already has the original transaction"}; !slices.Equal(notes, want) {
		t.Errorf("recovery history %q", notes)
	}
	h := settleSubmitted(t, l, id)
	eq(t, "attempts", count(t, l, "attempts"), 1)
	eq(t, "events", count(t, l, "events"), 1)
	checkFinal(t, l, h)
}

func TestP3_06_S08_ReplacedPendingBlock(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "")
	id := submit(t, l)
	old, err := l.Chain.Mine(ctx, 1)
	ok(t, err)
	_, err = l.AwaitState(ctx, id, "included")
	ok(t, err)
	// A competing branch without the transaction wins and is accepted.
	_, err = l.Chain.Fork(ctx, old.Height-1, false)
	ok(t, err)
	repl, err := l.Chain.Mine(ctx, 1)
	ok(t, err)
	if repl.Hash == old.Hash || repl.Height != old.Height {
		t.Fatalf("block %v was not replaced by %v", old, repl)
	}
	_, err = l.Chain.Accept(ctx, repl.Height)
	ok(t, err)
	v, err := l.AwaitState(ctx, id, "submitted")
	ok(t, err)
	if !slices.ContainsFunc(v.History, func(h historyRow) bool { return h.State == "checking" }) {
		t.Errorf("no checking state in %+v", v.History)
	}
	rep, err := l.Report(ctx, "O", repl.Height)
	ok(t, err)
	eq(t, "journal after replacement", rep.LedgerSettled, 0)
	eq(t, "superseded events kept", count(t, l, "events e JOIN blocks b ON b.hash=e.block_hash WHERE b.status='superseded'"), 1)

	h := settleSubmitted(t, l, id)
	eq(t, "events seen", count(t, l, "events"), 2)
	eq(t, "attempts", count(t, l, "attempts"), 1)
	checkFinal(t, l, h)
}

func TestP3_06_S09_Rebuild(t *testing.T) {
	t.Parallel()
	l := newLab(t, 2, "")
	settleSubmitted(t, l, submit(t, l))
	d := harness.Draft{Invoice: "INV-1001", Buyer: "C", Seller: "S", CashCents: "70001", ExpiresAt: "2030-01-01T12:00:00Z"}
	second, err := l.Authorize(ctx, "k2", d)
	ok(t, err)
	_, err = l.AwaitState(ctx, second, "submitted")
	ok(t, err)
	// A losing sale and a cancellation are part of the history too.
	d.Buyer, d.CashCents = "B", "10"
	loser, err := l.Authorize(ctx, "k3", d)
	ok(t, err)
	_, err = l.AwaitState(ctx, loser, "submitted")
	ok(t, err)
	d.Invoice = "INV-1002"
	var a harness.Answer
	_, err = l.Call(ctx, "R", "POST", "/instructions", "k4", d, &a)
	ok(t, err)
	code, err := l.Call(ctx, "R", "POST", "/instructions/"+a.ID+"/cancel", "", nil, &a)
	ok(t, err)
	eq(t, "cancel", code, okStatus)
	ok(t, harness.Wait(10e9, func() (bool, error) { return count(t, l, "attempts WHERE action='cancel' AND status='sent'") == 1, nil }))
	settleSubmitted(t, l, second)
	_, err = l.AwaitState(ctx, loser, "failed")
	ok(t, err)
	_, err = l.Chain.Mine(ctx, 5)
	ok(t, err)
	h, err := l.MineAndAccept(ctx)
	ok(t, err)
	clean := checkFinal(t, l, h)

	before := dump(t, l.DSN)
	for _, batch := range []int{1, 3, 1000} {
		rep, dsn, err := l.Rebuild(ctx, batch)
		ok(t, err)
		if fmt.Sprintf("%+v", sorted(rep)) != fmt.Sprintf("%+v", sorted(clean)) {
			t.Errorf("batch %d: rebuilt report %+v, clean run %+v", batch, rep, clean)
		}
		if got := dump(t, dsn); got != before {
			t.Errorf("batch %d: rebuilt records differ\nrebuilt: %s\nclean:   %s", batch, got, before)
		}
	}
	eq(t, "source after rebuild", dump(t, l.DSN), before)
}

func sorted(r service.Report) service.Report {
	slices.SortFunc(r.Rows, func(a, b service.Position) int {
		return slices.Compare([]string{a.Owner, a.Asset}, []string{b.Owner, b.Asset})
	})
	return r
}

// offByOne misreports one balance and passes everything else through.
type offByOne struct {
	chain.Chain
	who common.Address
}

func (o offByOne) Balances(ctx context.Context, at common.Hash, q []chain.Holding) ([]*big.Int, error) {
	out, err := o.Chain.Balances(ctx, at, q)
	for i := range out {
		if q[i].Owner == o.who && q[i].Invoice == nil {
			out[i] = new(big.Int).Sub(out[i], big.NewInt(1))
		}
	}
	return out, err
}

func TestP3_06_S10_ReconciliationAlert(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "")
	h := settleSubmitted(t, l, submit(t, l))
	checkFinal(t, l, h)
	l.Kill()

	node, err := chain.Dial(ctx, l.URL, l.Deployment.Contracts, l.Deployment.ChainID)
	ok(t, err)
	defer node.Close()
	before := dump(t, l.DSN)
	for who, want := range map[string]string{"S": "99999", "B": "24999"} {
		liar := offByOne{node, fixtures.Load().Actor(who).Address()}
		s, err := service.New(ctx, l.Pool, liar, l.Deployment)
		ok(t, err)
		rep, err := s.Reconcile(ctx, h)
		ok(t, err)
		eq(t, "balanced", rep.Balanced, false)
		eq(t, "differences", rep.Differences, 1)
		eq(t, "height", rep.Height, h)
		for _, r := range rep.Rows {
			if r.Owner == who && r.Asset == "CASH" {
				eq(t, "difference", r.Difference, "-1")
				eq(t, "observed", r.Observed, want)
			} else {
				eq(t, "difference of "+r.Owner+" "+r.Asset, r.Difference, "0")
			}
		}
	}
	eq(t, "database records", dump(t, l.DSN), before)
	s, err := service.New(ctx, l.Pool, node, l.Deployment)
	ok(t, err)
	rep, err := s.Reconcile(ctx, h)
	ok(t, err)
	eq(t, "honest reader", rep.Balanced, true)
}
