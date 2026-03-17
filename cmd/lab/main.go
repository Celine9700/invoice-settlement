// Command lab runs the recovery demo and the load measurements.
//
//	lab demo
//	lab bench [-invoices 100,1000] [-clients 1,10] [-label text]
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"settlement/harness"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: lab demo|bench")
	}
	var err error
	switch os.Args[1] {
	case "demo":
		err = demo(context.Background())
	case "bench":
		err = bench(context.Background(), os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		log.Fatal(err)
	}
}

func writeJSON(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(harness.Root(), "results", name), append(b, '\n'), 0o644)
}

// demo sells INV-07 and kills the service just after broadcast.
// On restart the service should find the sale exactly once.
func demo(ctx context.Context) error {
	say := func(f string, a ...any) { fmt.Printf(f+"\n", a...) }
	say("Local simulation: fictional parties, test cash, finality is a fixture signal.\n")
	pg, err := harness.StartPostgres(true)
	if err != nil {
		return err
	}
	defer pg.Stop()
	l, err := harness.NewLab(ctx, pg, 0, 0)
	if err != nil {
		return err
	}
	defer l.Close()
	if err := l.StartService("after_broadcast"); err != nil {
		return err
	}
	say("1. Opening: B holds 125000 cents, S holds INV-07. R drafts, B and S consent, O approves.")
	id, err := l.Authorize(ctx, "demo-42", harness.SET042())
	if err != nil {
		return err
	}
	var a harness.Answer
	if _, err := l.Call(ctx, "O", "GET", "/instructions/"+id, "", nil, &a); err != nil {
		return err
	}
	say("   %s: %s", id, a.Preview.Summary)
	if err := l.AwaitFailpoint("after_broadcast"); err != nil {
		return err
	}
	say("2. The transaction is broadcast. SIGKILL before the service records the answer.")
	l.Kill()
	var status string
	if err := l.Pool.QueryRow(ctx, `SELECT status FROM attempts WHERE instruction_id=$1`, id).Scan(&status); err != nil {
		return err
	}
	say("   Stored attempt is still %q: the service does not know what happened.", status)
	if err := l.StartService(""); err != nil {
		return err
	}
	if _, err := l.AwaitState(ctx, id, "submitted"); err != nil {
		return err
	}
	say("3. Restarted. It asked about the original transaction instead of sending another.")
	h, err := l.MineAndAccept(ctx)
	if err != nil {
		return err
	}
	v, err := l.AwaitState(ctx, id, "settled")
	if err != nil {
		return err
	}
	for _, x := range v.History {
		say("   %-10s %s", x.State, x.Note)
	}
	rep, err := l.Report(ctx, "O", h)
	if err != nil {
		return err
	}
	say("4. Reconciliation at accepted height %d:", rep.Height)
	say("   %-6s %-7s %10s %10s %10s", "owner", "asset", "expected", "observed", "difference")
	got := map[string]string{}
	for _, r := range rep.Rows {
		say("   %-6s %-7s %10s %10s %10s", r.Owner, r.Asset, r.Expected, r.Observed, r.Difference)
		got[r.Owner+" "+r.Asset] = r.Observed
	}
	if err := writeJSON("demo-reconciliation.json", rep); err != nil {
		return err
	}
	if !rep.Balanced || got["B CASH"] != "25000" || got["S CASH"] != "100000" || got["B INV-07"] != "1" || rep.LedgerSettled != 1 || len(v.Attempts) != 1 {
		return fmt.Errorf("demo ended in the wrong state: %+v", rep)
	}
	say("\nOne transaction, one journal entry, zero difference.")
	return nil
}
