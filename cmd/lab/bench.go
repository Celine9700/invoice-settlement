package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"settlement/fixtures"
	"settlement/harness"
)

const (
	priceCents = 100
	inFlight   = 20 // settlements interrupted for the recovery measurement
	blockEvery = 50 * time.Millisecond
)

type result struct {
	Variant       string   `json:"variant"`
	Invoices      int      `json:"invoices"`
	Clients       int      `json:"clients"`
	Seconds       float64  `json:"seconds"`
	APIp50ms      float64  `json:"apiP50Ms"`
	APIp95ms      float64  `json:"apiP95Ms"`
	APICalls      int      `json:"apiPosts"`
	PostingP50ms  *float64 `json:"acceptanceToPostingP50Ms"` // null where nothing waits for acceptance
	PostingP95ms  *float64 `json:"acceptanceToPostingP95Ms"`
	RecoverySec   *float64 `json:"recoverySeconds"`
	RecoveryCount int      `json:"recoveredSettlements"`
	Duplicates    int      `json:"duplicates"`
	Unmatched     int      `json:"unmatchedBalances"`
	Errors        []string `json:"errors"`
}

type stats struct {
	mu    sync.Mutex
	calls []float64
	errs  []string
}

func (s *stats) timed(f func() error) error {
	t := time.Now()
	err := f()
	d := float64(time.Since(t).Microseconds()) / 1000
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, d)
	if err != nil {
		s.errs = append(s.errs, err.Error())
	}
	return err
}

// quantile uses the nearest rank.
func quantile(xs []float64, q float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	xs = slices.Clone(xs)
	slices.Sort(xs)
	i := int(q*float64(len(xs))+0.999999) - 1
	return xs[min(max(i, 0), len(xs)-1)]
}

func numbers(s string) ([]int, error) {
	var out []int
	for _, p := range strings.Split(s, ",") {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 5000 {
			return nil, fmt.Errorf("bad count %q", p)
		}
		out = append(out, n)
	}
	return out, nil
}

func bench(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	inv := fs.String("invoices", "100,1000", "invoice counts")
	cl := fs.String("clients", "1,10", "client counts")
	label := fs.String("label", "full run", "recorded with the results")
	fs.Parse(args)
	invoices, err := numbers(*inv)
	if err != nil {
		return err
	}
	clients, err := numbers(*cl)
	if err != nil {
		return err
	}
	pg, err := harness.StartPostgres(true)
	if err != nil {
		return err
	}
	defer pg.Stop()
	var out []result
	fmt.Printf("%-9s %8s %7s %8s %8s %8s %10s %9s %6s\n", "variant", "invoices", "clients", "seconds", "p50 ms", "p95 ms", "post p95", "recovery", "errors")
	for _, n := range invoices {
		for _, c := range clients {
			for _, run := range []func(context.Context, *harness.Postgres, int, int) (result, error){ledgerRun, sqlOnlyRun} {
				r, err := run(ctx, pg, n, c)
				if err != nil {
					return err
				}
				out = append(out, r)
				show := func(p *float64) string {
					if p == nil {
						return "n/a"
					}
					return fmt.Sprintf("%.2f", *p)
				}
				fmt.Printf("%-9s %8d %7d %8.2f %8.2f %8.2f %10s %9s %6d\n", r.Variant, n, c, r.Seconds, r.APIp50ms, r.APIp95ms, show(r.PostingP95ms), show(r.RecoverySec), len(r.Errors))
			}
		}
	}
	cpu, _ := exec.Command("sh", "-c", "grep -m1 'model name' /proc/cpuinfo | cut -d: -f2-").Output()
	load, _ := os.ReadFile("/proc/loadavg")
	name := "bench-" + time.Now().UTC().Format("20060102T150405Z") + ".json"
	fmt.Println("raw results: results/" + name)
	return writeJSON(name, map[string]any{"label": *label, "simulated": "local devchain; acceptance is a fixture signal, so nothing here measures network finality",
		"cpu": strings.TrimSpace(string(cpu)), "threads": runtime.NumCPU(), "go": runtime.Version(), "loadavg": strings.TrimSpace(string(load)),
		"blockIntervalMs": blockEvery.Milliseconds(), "postgres": "16, fsync on, unix socket", "runs": out})
}

// each splits calls to f across clients, one call per index from 0 to n-1.
func each(n, clients int, f func(int)) time.Duration {
	start := time.Now()
	next := make(chan int)
	var wg sync.WaitGroup
	for range clients {
		wg.Go(func() {
			for i := range next {
				f(i)
			}
		})
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
	return time.Since(start)
}

func draftFor(i int) harness.Draft {
	return harness.Draft{Invoice: fixtures.InvoiceName(int64(1001 + i)), Buyer: "B", Seller: "S",
		CashCents: strconv.Itoa(priceCents), ExpiresAt: "2030-01-02T12:00:00Z"}
}

// workflow times just the four POST requests needed to settle one invoice.
func workflow(ctx context.Context, l *harness.Lab, s *stats, i int) {
	var a harness.Answer
	post := func(who, path, key string, body any) error {
		return s.timed(func() error {
			var r harness.Answer
			code, err := l.Call(ctx, who, "POST", path, key, body, &r)
			if err != nil {
				return err
			}
			if code/100 != 2 {
				return fmt.Errorf("%s: status %d: %+v", path, code, r.Error)
			}
			a = r
			return nil
		})
	}
	if post("R", "/instructions", fmt.Sprintf("bench-%d", i), draftFor(i)) != nil {
		return
	}
	id, yes := a.ID, map[string]string{"decision": "approve", "termsHash": a.TermsHash}
	for _, step := range [][2]string{{"B", "consents"}, {"S", "consents"}, {"O", "approval"}} {
		if post(step[0], "/instructions/"+id+"/"+step[1], "", yes) != nil {
			return
		}
	}
}

func ledgerRun(ctx context.Context, pg *harness.Postgres, n, clients int) (result, error) {
	r := result{Variant: "ledger", Invoices: n, Clients: clients, RecoveryCount: inFlight}
	l, err := harness.NewLab(ctx, pg, n+inFlight, int64(n+inFlight)*priceCents)
	if err != nil {
		return r, err
	}
	defer l.Close()
	if err := l.StartService(""); err != nil {
		return r, err
	}
	settled := func(want int) func() (bool, error) {
		return func() (bool, error) {
			var got int
			err := l.Pool.QueryRow(ctx, `SELECT count(*) FROM journal_entries`).Scan(&got)
			return got >= want, err
		}
	}
	accepted, stopMiner := mine(ctx, l)
	s := &stats{}
	start := time.Now()
	each(n, clients, func(i int) { workflow(ctx, l, s, i) })
	err = harness.Wait(10*time.Minute, settled(n))
	r.Seconds = time.Since(start).Seconds()
	if e := stopMiner(); e != nil || err != nil {
		return r, fmt.Errorf("settling %d invoices: %v, miner: %v", n, err, e)
	}
	r.APIp50ms, r.APIp95ms, r.APICalls = quantile(s.calls, .5), quantile(s.calls, .95), len(s.calls)

	rows, err := l.Pool.Query(ctx, `SELECT height, posted_at FROM journal_entries`)
	if err != nil {
		return r, err
	}
	var delays []float64
	for rows.Next() {
		var h uint64
		var at time.Time
		if err := rows.Scan(&h, &at); err != nil {
			return r, err
		}
		delays = append(delays, float64(at.Sub(accepted(h)).Microseconds())/1000)
	}
	if rows.Err() != nil {
		return r, rows.Err()
	}
	p50, p95 := quantile(delays, .5), quantile(delays, .95)
	r.PostingP50ms, r.PostingP95ms = &p50, &p95

	// Kill the service after submission. Let the ledger accept the transactions before we restart.
	each(inFlight, clients, func(i int) { workflow(ctx, l, s, n+i) })
	if err := harness.Wait(time.Minute, func() (bool, error) {
		var open int
		err := l.Pool.QueryRow(ctx, `SELECT count(*) FROM attempts WHERE status='sent'`).Scan(&open)
		return open == inFlight, err
	}); err != nil {
		return r, fmt.Errorf("submitting the interrupted batch: %w", err)
	}
	l.Kill()
	if _, err := l.MineAndAccept(ctx); err != nil {
		return r, err
	}
	start = time.Now()
	if err := l.StartService(""); err != nil {
		return r, err
	}
	if err := harness.Wait(time.Minute, settled(n+inFlight)); err != nil {
		return r, fmt.Errorf("recovery: %w", err)
	}
	rec := time.Since(start).Seconds()
	r.RecoverySec = &rec
	rep, err := l.Report(ctx, "O", 0)
	if err != nil {
		return r, err
	}
	r.Unmatched, r.Duplicates = rep.Differences, rep.LedgerSettled-(n+inFlight)
	r.Errors = append(slices.Clone(s.errs), rep.Unresolved...)
	return r, nil
}

// mine seals and accepts blocks at regular intervals and records
// when the ledger accepted each one.
func mine(ctx context.Context, l *harness.Lab) (func(uint64) time.Time, func() error) {
	var mu sync.Mutex
	at := map[uint64]time.Time{}
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				done <- nil
				return
			case <-time.After(blockEvery):
			}
			b, err := l.Chain.Mine(ctx, 1)
			if err == nil {
				mu.Lock()
				at[b.Height] = time.Now()
				mu.Unlock()
				_, err = l.Chain.Accept(ctx, b.Height)
			}
			if err != nil {
				done <- err
				return
			}
		}
	}()
	return func(h uint64) time.Time {
		mu.Lock()
		defer mu.Unlock()
		return at[h]
	}, func() error { close(stop); return <-done }
}
