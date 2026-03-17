package contracts_test

import (
	"fmt"
	"math/big"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"

	"settlement/devchain"
	"settlement/reference"
)

// sequence drives the contracts and the reference model with the same random
// operations and compares them after every step.
type sequence struct {
	*world
	r         *rand.Rand
	model     *reference.Ledger
	rules     reference.Rules
	redeemed  *big.Int
	issued    *big.Int
	everTaken map[int64]bool
	ids       int
	outcomes  map[string]int
}

var holders = []string{"buyer", "buyer2", "seller"}

func pick[T any](r *rand.Rand, xs ...T) T { return xs[r.IntN(len(xs))] }

func (s *sequence) someTerms() (deal, reference.Terms, reference.Consent) {
	r := s.r
	// Mix a few reused IDs into the new ones.
	s.ids++
	n := s.ids
	if r.IntN(5) == 0 {
		n = 1 + r.IntN(s.ids)
	}
	id := fmt.Sprintf("SEQ-%d", n)
	d := s.deal(id, pick(r, holders[:2]...), int64(1+r.IntN(5)), pick(r, int64(r.IntN(400)), int64(r.IntN(50_000))))
	// Usually whoever holds the invoice sells it, so invoices keep moving.
	seller := s.model.Invoice[d.terms.InvoiceId.String()]
	if seller == "" || r.IntN(4) == 0 {
		seller = pick(r, holders...)
	}
	d.terms.Seller, d.seller = s.addr(seller), seller
	if seller == d.buyer && r.IntN(8) > 0 {
		d.buyer = map[string]string{"buyer": "buyer2", "buyer2": "buyer"}[d.buyer]
		d.terms.Buyer = s.addr(d.buyer)
	}
	if r.IntN(20) == 0 {
		d.terms.ExpiresAt = s.now() + uint64(r.IntN(3)) // around the boundary
	}
	if r.IntN(25) == 0 {
		d.terms.CashCents = new(big.Int).Lsh(big.NewInt(1), pick(r, uint(63), 64, 200))
	}
	switch r.IntN(16) {
	case 0:
		d.buyer = pick(r, "", "outsider", "seller")
	case 1:
		d.seller = pick(r, "", "outsider", "buyer")
	case 2:
		d.approver = pick(r, "", "outsider", "requester", "buyer", "seller")
	case 3:
		d.approver = "approver2"
	case 4:
		if r.IntN(2) == 0 {
			d.domain.ChainID = big.NewInt(1)
		} else {
			d.domain.Contract = s.at["cash"]
		}
	}
	here := d.domain == s.domain
	t := reference.Terms{ID: id, Requester: "requester", Buyer: s.names[d.terms.Buyer], Seller: seller,
		Invoice: d.terms.InvoiceId.String(), Cents: d.terms.CashCents, ExpiresAt: d.terms.ExpiresAt}
	c := reference.Consent{Buyer: here && d.buyer == t.Buyer, Seller: here && d.seller == t.Seller}
	if here {
		c.Approver = d.approver
	}
	return d, t, c
}

func (s *sequence) step() (what string) {
	r := s.r
	switch op := r.IntN(20); {
	case op < 12:
		d, t, c := s.someTerms()
		before := s.snapshot()
		s.rules.Now = s.now() + 1
		want := s.model.Refusal(s.rules, t, c)
		got := s.settle(d)
		what = fmt.Sprintf("settle %+v consent %+v: %q", t, c, got)
		if got != want {
			s.t.Errorf("%s, model says %q", what, want)
		}
		s.outcomes[got]++
		if got != "" {
			if after := s.snapshot(); after != before {
				s.t.Errorf("%s changed balances from %s to %s", what, before, after)
			}
			return what
		}
		if err := s.model.Apply(reference.Movement{ID: t.ID, Buyer: t.Buyer, Seller: t.Seller, Invoice: t.Invoice, Cents: t.Cents}); err != nil {
			s.t.Errorf("model cannot apply an accepted settlement: %v", err)
		}
	case op < 14:
		to, n := pick(r, holders...), big.NewInt(int64(1+r.IntN(60_000)))
		what = fmt.Sprintf("issue %s to %s", n, to)
		if got := s.send("issuer", "cash", "issue", s.addr(to), n); (got == "") != s.rules.Eligible[to] {
			s.t.Errorf("%s: %q", what, got)
		} else if got == "" {
			s.model.Cash[to] = new(big.Int).Add(s.model.Cash[to], n)
			s.issued.Add(s.issued, n)
		}
	case op < 15:
		from, n := pick(r, holders...), big.NewInt(int64(1+r.IntN(30_000)))
		what = fmt.Sprintf("%s redeems %s", from, n)
		ok := s.rules.Eligible[from] && s.model.Cash[from].Cmp(n) >= 0
		if got := s.send(from, "cash", "redeem", n); (got == "") != ok {
			s.t.Errorf("%s: %q", what, got)
		} else if ok {
			s.model.Cash[from] = new(big.Int).Sub(s.model.Cash[from], n)
			s.redeemed.Add(s.redeemed, n)
		}
	case op < 16:
		from, to := pick(r, holders...), pick(r, holders...)
		what = fmt.Sprintf("%s sends 1 cent to %s directly", from, to)
		if got := s.send(from, "cash", "transfer", s.addr(to), big.NewInt(1)); got == "" {
			s.t.Errorf("%s succeeded", what)
		}
	case op < 18:
		h, ok := pick(r, holders...), r.IntN(5) > 0
		what = fmt.Sprintf("eligible[%s]=%v", h, ok)
		s.must("admin", "policy", "setEligible", s.addr(h), ok)
		s.rules.Eligible[h] = ok
	case op < 19:
		a, on := pick(r, "approver", "approver2"), r.IntN(5) > 0
		what = fmt.Sprintf("approver[%s]=%v", a, on)
		s.must("admin", "settlement", map[bool]string{true: "grantRole", false: "revokeRole"}[on], devchain.Role("APPROVER"), s.addr(a))
		s.rules.Approvers[a] = on
	default:
		n, to := int64(1+r.IntN(5)), pick(r, holders...)
		what = fmt.Sprintf("issue invoice %d to %s", n, to)
		ok := !s.everTaken[n] && s.rules.Eligible[to]
		if got := s.send("issuer", "invoice", "issue", s.addr(to), big.NewInt(n)); (got == "") != ok {
			s.t.Errorf("%s: %q", what, got)
		} else if ok {
			s.everTaken[n] = true
			s.model.Invoice[strconv.FormatInt(n, 10)] = to
		}
	}
	return what
}

func (s *sequence) snapshot() string {
	out := ""
	for _, h := range holders {
		out += fmt.Sprintf("%s=%d ", h, s.cash(h))
	}
	for i := int64(1); i <= 5; i++ {
		out += fmt.Sprintf("%d:%s ", i, s.owner(i))
	}
	return out
}

func (s *sequence) checkInvariants() {
	sum := new(big.Int)
	for _, h := range holders {
		got := big.NewInt(s.cash(h))
		sum.Add(sum, got)
		if got.Cmp(s.model.Cash[h]) != 0 {
			s.t.Errorf("cash of %s is %s, model has %s", h, got, s.model.Cash[h])
		}
	}
	// Only issuance and redemption can change the total cash supply.
	want := new(big.Int).Sub(s.issued, s.redeemed)
	if supply := s.view("cash", "totalSupply").(*big.Int); supply.Cmp(want) != 0 || sum.Cmp(want) != 0 {
		s.t.Errorf("supply %s, holders have %s, issued minus redeemed is %s", supply, sum, want)
	}
	// Each live invoice must have exactly one owner across all accounts.
	units := int64(0)
	for _, h := range holders {
		units += s.view("invoice", "balanceOf", s.addr(h)).(*big.Int).Int64()
	}
	eq(s.t, "invoice units held", units, int64(len(s.everTaken)))
	for n := range s.everTaken {
		eq(s.t, fmt.Sprintf("owner of invoice %d", n), s.owner(n), s.model.Invoice[strconv.FormatInt(n, 10)])
	}
	for id, n := range s.settled {
		if n != 1 {
			s.t.Errorf("settlement %s executed %d times", id, n)
		}
	}
	eq(s.t, "settlements", len(s.settled), len(s.model.Settled))
}

func runSequence(t *testing.T, seed uint64, steps int) {
	t.Logf("SEED=%d (rerun with SEED=%d go test -run TestP3_05_Invariants ./contracts/test)", seed, seed)
	t.Cleanup(func() {
		if t.Failed() {
			recordSeed(t, t.Name(), seed)
		}
	})
	w := newWorld(t, nil)
	model, err := reference.NewLedger(map[string]string{"buyer": "0", "buyer2": "0", "seller": "0"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &sequence{world: w, r: rand.New(rand.NewPCG(seed, 3)), model: model, issued: new(big.Int), redeemed: new(big.Int),
		everTaken: map[int64]bool{}, outcomes: map[string]int{}, rules: reference.Rules{Eligible: map[string]bool{"buyer": true, "buyer2": true, "seller": true},
			Approvers: map[string]bool{"approver": true, "approver2": true}, Cancelled: map[string]bool{}}}
	for _, b := range holders[:2] {
		n := big.NewInt(100_000)
		w.must("issuer", "cash", "issue", w.addr(b), n)
		model.Cash[b], _ = new(big.Int).SetString("100000", 10)
		s.issued.Add(s.issued, n)
	}
	for i := int64(1); i <= 3; i++ {
		w.must("issuer", "invoice", "issue", w.addr("seller"), big.NewInt(i))
		s.everTaken[i], model.Invoice[strconv.FormatInt(i, 10)] = true, "seller"
	}
	for i := range steps {
		what := s.step()
		s.checkInvariants()
		if t.Failed() {
			t.Fatalf("SEED=%d step %d: %s", seed, i, what)
		}
	}
	t.Logf("outcomes: %v", s.outcomes)
	if s.outcomes[""] < 10 || len(s.outcomes) < 5 {
		t.Errorf("sequence too narrow to mean anything: %v", s.outcomes)
	}
}

func TestP3_05_Invariants(t *testing.T) {
	seeds := []uint64{1, 2, 3, uint64(os.Getpid())<<20 ^ rand.Uint64()>>32}
	if v := os.Getenv("SEED"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		seeds = []uint64{n}
	}
	for _, seed := range seeds {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()
			runSequence(t, seed, 250)
		})
	}
}

// Drop one cent from the model. The checker should be that picky.
func TestP3_05_InvariantCheckerNoticesOneCent(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil).fund()
	model, err := reference.NewLedger(map[string]string{"buyer": "125000", "buyer2": "200000", "seller": "0"}, map[string]string{"7": "seller"})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "settle", w.settle(w.deal("SET-042", "buyer", 7, 100_000)), "")
	if err := model.Apply(reference.Movement{ID: "SET-042", Buyer: "buyer", Seller: "seller", Invoice: "7", Cents: big.NewInt(99_999)}); err != nil {
		t.Fatal(err)
	}
	if model.Cash["buyer"].Int64() == w.cash("buyer") {
		t.Error("a one-cent error went unnoticed")
	}
}
