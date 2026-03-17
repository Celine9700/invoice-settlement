package service_test

import (
	"math/big"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"settlement/fixtures"
	"settlement/reference"
)

// Use the reference model to replay each fixture from its opening
// balances and check that the listed movements give the expected totals.
func TestP3_01_ScenarioTotals(t *testing.T) {
	f := fixtures.Load()
	eq(t, "frozen clock", f.Clock.Format("2006-01-02T15:04:05Z07:00"), "2030-01-01T11:00:00Z")
	src, err := os.ReadFile("p3_06_test.go")
	ok(t, err)
	all := fixtures.Scenarios()
	eq(t, "scenarios", len(all), 10)
	for _, s := range all {
		if !regexp.MustCompile(`(?m)^func ` + s.Test + `\(`).Match(src) {
			t.Errorf("%s: test %s does not exist", s.ID, s.Test)
		}
		invoices := map[string]string{}
		for k, v := range f.OpeningInvoices {
			invoices[k] = v
		}
		for k, v := range s.ExtraInvoices {
			invoices[k] = v
		}
		l, err := reference.NewLedger(f.OpeningCash, invoices)
		ok(t, err)
		total := l.Total().String()
		for _, m := range s.Accepted {
			cents, valid := reference.WholeCents(m[4])
			if !valid {
				t.Fatalf("%s: cents %q", s.ID, m[4])
			}
			ok(t, l.Apply(reference.Movement{ID: m[0], Buyer: m[1], Seller: m[2], Invoice: m[3], Cents: cents}))
		}
		sum := new(big.Int)
		for owner, want := range s.Cash {
			eq(t, s.ID+" cash of "+owner, l.Cash[owner].String(), want)
			n, _ := new(big.Int).SetString(want, 10)
			sum.Add(sum, n)
		}
		eq(t, s.ID+" hand totals add up to the opening cash", sum.String(), total)
		eq(t, s.ID+" invoices", len(s.Invoices), len(invoices))
		for inv, want := range s.Invoices {
			eq(t, s.ID+" holder of "+inv, l.Invoice[inv], want)
		}
	}
}

// Check each actor's permissions against the role table and make sure
// no two actors share a token.
func TestP3_01_ActorsAreDistinct(t *testing.T) {
	f := fixtures.Load()
	tokens, addresses := map[string]bool{}, map[string]bool{}
	for _, a := range f.Actors {
		if a.Token != "" && tokens[a.Token] || addresses[a.Address().Hex()] {
			t.Errorf("%s shares a token or an address", a.Alias)
		}
		tokens[a.Token], addresses[a.Address().Hex()] = true, true
	}
	for alias, role := range map[string]string{"R": "requester", "B": "buyer", "C": "buyer", "S": "seller", "O": "approver"} {
		if a := f.Actor(alias); len(a.Roles) != 1 || !a.Is(role) {
			t.Errorf("%s has roles %v, want only %s", alias, a.Roles, role)
		}
	}
}

// The reference model may not depend on anything it is meant to check.
func TestP3_01_ReferenceIsIndependent(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", "settlement/reference").Output()
	ok(t, err)
	eq(t, "non-standard packages", strings.TrimSpace(string(out)), "settlement/reference")
}
