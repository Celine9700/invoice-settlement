// Package reference models the accounting and settlement rules independently.
// It uses only the standard library so the tests can catch bugs in the
// service, journal or contracts without sharing their implementation.
package reference

import (
	"fmt"
	"maps"
	"math/big"
)

type Terms struct {
	ID, Requester, Buyer, Seller, Invoice string
	Cents                                 *big.Int
	ExpiresAt                             uint64
}

// Movement records the visible result of one accepted settlement.
type Movement struct {
	ID, Buyer, Seller, Invoice string
	Cents                      *big.Int
}

// Ledger holds whole cents per owner and one owner per invoice.
type Ledger struct {
	Cash    map[string]*big.Int
	Invoice map[string]string
	Settled map[string]bool
}

func NewLedger(cash map[string]string, invoices map[string]string) (*Ledger, error) {
	l := &Ledger{Cash: map[string]*big.Int{}, Invoice: maps.Clone(invoices), Settled: map[string]bool{}}
	if l.Invoice == nil {
		l.Invoice = map[string]string{}
	}
	for owner, s := range cash {
		n, ok := new(big.Int).SetString(s, 10)
		if !ok || n.Sign() < 0 {
			return nil, fmt.Errorf("opening cash of %s: %q", owner, s)
		}
		l.Cash[owner] = n
	}
	return l, nil
}

func (l *Ledger) cash(owner string) *big.Int {
	if l.Cash[owner] == nil {
		l.Cash[owner] = new(big.Int)
	}
	return l.Cash[owner]
}

// Apply records a movement or explains why it failed without changing the ledger.
func (l *Ledger) Apply(m Movement) error {
	switch {
	case l.Settled[m.ID]:
		return fmt.Errorf("%s settled twice", m.ID)
	case l.Invoice[m.Invoice] != m.Seller:
		return fmt.Errorf("%s: %s does not own %s", m.ID, m.Seller, m.Invoice)
	case m.Cents.Sign() <= 0 || l.cash(m.Buyer).Cmp(m.Cents) < 0:
		return fmt.Errorf("%s: %s cannot pay %s", m.ID, m.Buyer, m.Cents)
	}
	l.Cash[m.Buyer] = new(big.Int).Sub(l.cash(m.Buyer), m.Cents)
	l.Cash[m.Seller] = new(big.Int).Add(l.cash(m.Seller), m.Cents)
	l.Invoice[m.Invoice] = m.Buyer
	l.Settled[m.ID] = true
	return nil
}

// Total is all cash. A settlement never changes it.
func (l *Ledger) Total() *big.Int {
	sum := new(big.Int)
	for _, n := range l.Cash {
		sum.Add(sum, n)
	}
	return sum
}

// Rules lists the conditions a settlement must meet.
type Rules struct {
	Now       uint64
	Eligible  map[string]bool
	Approvers map[string]bool
	Cancelled map[string]bool // by settlement id
}

// Consent records who signed these exact terms for this ledger.
type Consent struct {
	Buyer, Seller bool
	Approver      string // "" if nobody valid signed
}

// Fresh reports whether the agreed price is still valid.
func Fresh(now, expiresAt uint64) bool { return now < expiresAt }

// Refusal names the first broken rule, in the published order, or "".
func (l *Ledger) Refusal(r Rules, t Terms, c Consent) string {
	limit := new(big.Int).Lsh(big.NewInt(1), 63)
	parties := map[string]bool{t.Requester: true, t.Buyer: true, t.Seller: true}
	switch {
	case t.ID == "" || len(parties) != 3 || parties[""] || t.Cents.Sign() <= 0 || t.Cents.Cmp(limit) >= 0:
		return "BadTerms"
	case l.Settled[t.ID]:
		return "AlreadySettled"
	case r.Cancelled[t.ID]:
		return "AlreadyCancelled"
	case !Fresh(r.Now, t.ExpiresAt):
		return "Expired"
	case !c.Buyer:
		return "BuyerConsentMissing"
	case !c.Seller:
		return "SellerConsentMissing"
	case !r.Approvers[c.Approver] || parties[c.Approver]:
		return "ApproverNotAllowed"
	case l.Invoice[t.Invoice] == "":
		return "ERC721NonexistentToken"
	case l.Invoice[t.Invoice] != t.Seller:
		return "NotInvoiceOwner"
	case l.cash(t.Buyer).Cmp(t.Cents) < 0:
		return "InsufficientCash"
	case !r.Eligible[t.Buyer] || !r.Eligible[t.Seller]:
		return "NotEligible"
	}
	return ""
}

// Allowed is the permission table for privileged contract calls.
func Allowed(role, call string) bool {
	return map[string]string{
		"setEligible": "admin", "grantRole": "admin",
		"issueCash": "issuer", "issueInvoice": "issuer",
		"settle": "operator", "cancel": "operator",
	}[call] == role
}

// WholeCents parses a positive amount that fits in 63 bits.
// It checks every digit and never rounds.
func WholeCents(s string) (*big.Int, bool) {
	n, ten := new(big.Int), big.NewInt(10)
	for i, c := range []byte(s) {
		if c < '0' || c > '9' || i == 0 && c == '0' || i >= 19 {
			return nil, false
		}
		n.Mul(n, ten).Add(n, big.NewInt(int64(c-'0')))
	}
	return n, s != "" && n.BitLen() <= 63
}
