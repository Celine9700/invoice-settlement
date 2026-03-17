package service_test

import (
	"math/big"
	"strings"
	"testing"
	"time"

	"settlement/chain"
	"settlement/harness"
)

func fourLines(t *testing.T, l *harness.Lab) {
	t.Helper()
	eq(t, "journal entries", count(t, l, "journal_entries"), 1)
	eq(t, "journal lines", count(t, l, "journal_lines"), 4)
	eq(t, "assets that do not net to zero", count(t, l, "(SELECT 1 FROM journal_lines GROUP BY asset HAVING sum(units)<>0) x"), 0)
	rep, err := l.Report(ctx, "O", 0)
	ok(t, err)
	eq(t, "balanced", rep.Balanced, true)
	for _, r := range rep.Rows {
		if r.Asset == "CASH" && r.Owner != "C" {
			eq(t, "cash of "+r.Owner, r.Observed, map[string]string{"B": "25000", "S": "100000"}[r.Owner])
		}
	}
}

// Kill the service after broadcast. Mine and accept the transaction
// while the service is down so it has to catch up on restart.
func TestP3_04_KillAfterBroadcast(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "after_broadcast")
	id, err := l.Authorize(ctx, "demo-42", harness.SET042())
	ok(t, err)
	ok(t, l.AwaitFailpoint("after_broadcast"))
	l.Kill()
	_, err = l.MineAndAccept(ctx)
	ok(t, err)
	ok(t, l.StartService(""))
	_, err = l.AwaitState(ctx, id, "settled")
	ok(t, err)
	eq(t, "attempts", count(t, l, "attempts"), 1)
	eq(t, "settlement events", count(t, l, "events"), 1)
	fourLines(t, l)
}

func TestP3_04_KillBeforeJournalCommit(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "before_journal_commit")
	id := submit(t, l)
	_, err := l.MineAndAccept(ctx)
	ok(t, err)
	ok(t, l.AwaitFailpoint("before_journal_commit"))
	l.Kill()
	eq(t, "entries after the kill", count(t, l, "journal_entries"), 0)
	eq(t, "lines after the kill", count(t, l, "journal_lines"), 0)
	eq(t, "settled after the kill", count(t, l, "instructions WHERE state='settled'"), 0)
	ok(t, l.StartService(""))
	_, err = l.AwaitState(ctx, id, "settled")
	ok(t, err)
	fourLines(t, l)
}

// Crash after saving the attempt. Recovery must send the same signed bytes.
func TestP3_04_KillBeforeBroadcast(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "before_broadcast")
	id, err := l.Authorize(ctx, "demo-42", harness.SET042())
	ok(t, err)
	ok(t, l.AwaitFailpoint("before_broadcast"))
	l.Kill()
	var stored string
	ok(t, l.Pool.QueryRow(ctx, `SELECT '0x'||encode(tx_hash,'hex') FROM attempts`).Scan(&stored))
	ok(t, l.StartService(""))
	v, err := l.AwaitState(ctx, id, "submitted")
	ok(t, err)
	eq(t, "transaction", v.Attempts[0].TxHash, stored)
	settleSubmitted(t, l, id)
	fourLines(t, l)
}

func TestP3_04_AcceptedHistoryChangeStopsTheWorker(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "")
	h := settleSubmitted(t, l, submit(t, l))
	_, err := l.Chain.Fork(ctx, h-1, true)
	ok(t, err)
	_, err = l.Chain.Mine(ctx, 2)
	ok(t, err)
	ok(t, harness.Wait(10*time.Second, func() (bool, error) { return count(t, l, "exceptions WHERE kind='accepted_history_changed'") == 1, nil }))
	d := harness.SET042()
	d.Buyer = "C"
	id, err := l.Authorize(ctx, "next", d) // drafting still works
	ok(t, err)
	time.Sleep(300 * time.Millisecond)
	eq(t, "dispatched while paused", count(t, l, "attempts WHERE instruction_id=$1", id), 0)
	eq(t, "journal kept", count(t, l, "journal_entries"), 1)
	rep, err := l.Report(ctx, "O", h)
	ok(t, err)
	if rep.Balanced || len(rep.Unresolved) != 1 || !strings.HasPrefix(rep.Unresolved[0], "accepted_history_changed") {
		t.Errorf("report hides the exception: %+v", rep)
	}
	// The pause survives a restart.
	l.Kill()
	ok(t, l.StartService(""))
	time.Sleep(300 * time.Millisecond)
	eq(t, "dispatched after restart", count(t, l, "attempts WHERE instruction_id=$1", id), 0)
	eq(t, "exceptions", count(t, l, "exceptions"), 1)
}

// Keep impossible contract events out of the journal.
func TestP3_04_ConflictingEvidenceNeedsReview(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*chain.Receipt, *chain.Event){
		"another price":      func(_ *chain.Receipt, e *chain.Event) { e.CashCents = big.NewInt(99_999) },
		"price over 64 bits": func(_ *chain.Receipt, e *chain.Event) { e.CashCents = new(big.Int).Lsh(big.NewInt(1), 255) },
		"another buyer":      func(_ *chain.Receipt, e *chain.Event) { e.Buyer[0]++ },
		"other terms":        func(_ *chain.Receipt, e *chain.Event) { e.TermsHash[0]++ },
		"unknown settlement": func(_ *chain.Receipt, e *chain.Event) { e.SettlementID = "SET-999" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newScripted(t)
			id, err := x.Authorize(ctx, "demo-42", harness.SET042())
			ok(t, err)
			ok(t, x.Svc.Tick(ctx))
			rc, ev, err := x.Settled(id, harness.SET042())
			ok(t, err)
			edit(&rc, &ev)
			x.Fix.Finalized = x.Fix.Add("a", []chain.Receipt{rc}, ev)
			for range 3 {
				ok(t, x.Svc.Tick(ctx))
			}
			eq(t, "journal entries", count(t, x.Lab, "journal_entries"), 0)
			eq(t, "exceptions", count(t, x.Lab, "exceptions WHERE kind='conflicting_evidence'"), 1)
			eq(t, "event kept", count(t, x.Lab, "events"), 1)
		})
	}
	t.Run("second event for a posted id", func(t *testing.T) {
		t.Parallel()
		x := newScripted(t)
		id, err := x.Authorize(ctx, "demo-42", harness.SET042())
		ok(t, err)
		ok(t, x.Svc.Tick(ctx))
		rc, ev, err := x.Settled(id, harness.SET042())
		ok(t, err)
		again := ev
		again.LogIndex = 9
		x.Fix.Finalized = x.Fix.Add("a", []chain.Receipt{rc}, ev, again)
		for range 3 {
			ok(t, x.Svc.Tick(ctx))
		}
		eq(t, "journal entries", count(t, x.Lab, "journal_entries"), 1)
		eq(t, "exceptions", count(t, x.Lab, "exceptions"), 1)
	})
}

// The journal rules hold even for someone writing SQL by hand.
func TestP3_04_DatabaseEnforcesTheJournal(t *testing.T) {
	t.Parallel()
	x := newScripted(t)
	id, err := x.Authorize(ctx, "demo-42", harness.SET042())
	ok(t, err)
	ok(t, x.Svc.Tick(ctx))
	rc, ev, err := x.Settled(id, harness.SET042())
	ok(t, err)
	x.Fix.Add("a", []chain.Receipt{rc}, ev) // in a pending block
	ok(t, x.Svc.Tick(ctx))
	entry := `INSERT INTO journal_entries (settlement_id, network, block_hash, tx_hash, log_index, height)
		SELECT 'SET-042', e.network, e.block_hash, e.tx_hash, e.log_index, b.height FROM events e JOIN blocks b ON b.hash=e.block_hash; `
	line := `INSERT INTO journal_lines VALUES `
	good := `('SET-042',1,'B','CASH',-100000),('SET-042',2,'S','CASH',100000),('SET-042',3,'S','INV-07',-1),('SET-042',4,'B','INV-07',1)`
	refuse := func(name, sql string) {
		t.Helper()
		if _, err := x.Pool.Exec(ctx, sql); err == nil { // one implicit transaction
			t.Errorf("database accepted %s", name)
		}
	}
	refuse("a journal from a pending block", entry+line+good)
	x.Fix.Finalized = x.Fix.Blocks[len(x.Fix.Blocks)-1].Ref
	_, err = x.Pool.Exec(ctx, `UPDATE blocks SET status='accepted'`)
	ok(t, err)
	refuse("no lines", entry)
	refuse("three lines", entry+line+`('SET-042',1,'B','CASH',-100000),('SET-042',2,'S','CASH',100000),('SET-042',3,'S','INV-07',-1)`)
	refuse("one cent off", entry+line+strings.Replace(good, "'CASH',100000", "'CASH',99999", 1))
	refuse("a fifth line", entry+line+good+`,('SET-042',5,'C','CASH',1)`)
	eq(t, "entries", count(t, x.Lab, "journal_entries"), 0)
	ok(t, x.Svc.Tick(ctx))
	eq(t, "entries", count(t, x.Lab, "journal_entries"), 1)
	refuse("a second header", entry)
	refuse("an edited line", `UPDATE journal_lines SET units=units+1`)
	refuse("a deleted line", `DELETE FROM journal_lines`)
	refuse("a truncated journal", `TRUNCATE journal_lines, journal_entries`)
}
