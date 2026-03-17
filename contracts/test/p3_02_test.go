package contracts_test

import (
	"math/big"
	"testing"

	"settlement/chain"
)

const untouched = "buyer 125000, buyer2 200000, seller 0, invoice 7 with seller"

func TestP3_02_ExchangeMovesBothAssets(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil).fund()
	d := w.deal("SET-042", "buyer", 7, 100_000)
	if got := w.view("settlement", "termsHash", d.terms).([32]byte); got != w.domain.TermsHash(d.terms) {
		t.Fatalf("Go and Solidity hash the terms differently")
	}
	eq(t, "settle", w.settle(d), "")
	eq(t, "holdings", w.holdings(), "buyer 25000, buyer2 200000, seller 100000, invoice 7 with buyer")
	eq(t, "second settle", w.settle(d), "AlreadySettled")
}

// Both parties keep their assets if consent is missing, the buyer
// is short on cash, or the transaction lands at expiry.
func TestP3_02_RefusalsPreserveAssets(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil).fund()
	base := func() deal { return w.deal("SET-042", "buyer", 7, 100_000) }
	for _, c := range []struct {
		name, want string
		edit       func(*deal)
	}{
		{"buyer withholds", "BuyerConsentMissing", func(d *deal) { d.buyer = "" }},
		{"seller withholds", "SellerConsentMissing", func(d *deal) { d.seller = "" }},
		{"buyer signs for seller", "SellerConsentMissing", func(d *deal) { d.seller = "buyer" }},
		{"nobody approves", "ApproverNotAllowed", func(d *deal) { d.approver = "" }},
		{"requester approves", "ApproverNotAllowed", func(d *deal) { d.approver = "requester" }},
		{"outsider approves", "ApproverNotAllowed", func(d *deal) { d.approver = "outsider" }},
		{"one cent too much", "InsufficientCash", func(d *deal) { d.terms.CashCents = big.NewInt(125_001) }},
		{"zero price", "BadTerms", func(d *deal) { d.terms.CashCents = new(big.Int) }},
		{"buyer is seller", "BadTerms", func(d *deal) { d.terms.Buyer, d.buyer = w.addr("seller"), "seller" }},
		{"wrong invoice", "ERC721NonexistentToken", func(d *deal) { d.terms.InvoiceId = big.NewInt(8) }},
	} {
		d := base()
		c.edit(&d)
		eq(t, c.name, w.settle(d), c.want)
		eq(t, "holdings after "+c.name, w.holdings(), untouched)
	}
	// Changing the price invalidates the signatures.
	d := base()
	h := w.domain.TermsHash(d.terms)
	b, s, a := w.sign(h, "buyer"), w.sign(h, "seller"), w.sign(h, "approver")
	d.terms.CashCents = big.NewInt(99_999)
	eq(t, "price changed after signing", w.send("operator", "settlement", "settle", d.terms, b, s, a), "BuyerConsentMissing")

	w.nextBlockAt(expiry)
	eq(t, "at expiry", w.settle(base()), "Expired")
	eq(t, "block time", w.now(), expiry)
	eq(t, "holdings at expiry", w.holdings(), untouched)
}

func TestP3_02_LastSecondBeforeExpiryWorks(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil).fund()
	w.nextBlockAt(expiry - 1)
	eq(t, "settle", w.settle(w.deal("SET-042", "buyer", 7, 100_000)), "")
	eq(t, "block time", w.now(), expiry-1)
}

func TestP3_02_TwoBuyersCannotBothPurchase(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil).fund()
	eq(t, "first", w.settle(w.deal("SET-042", "buyer", 7, 100_000)), "")
	eq(t, "second", w.settle(w.deal("SET-043", "buyer2", 7, 150_000)), "NotInvoiceOwner")
	eq(t, "holdings", w.holdings(), "buyer 25000, buyer2 200000, seller 100000, invoice 7 with buyer")
}

func TestP3_02_Cancellation(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil).fund()
	cancel := func(d deal, by string) string {
		return w.send("operator", "settlement", "cancel", d.terms, w.sign(w.domain.CancelHash(w.domain.TermsHash(d.terms)), by))
	}
	d := w.deal("SET-042", "buyer", 7, 100_000)
	eq(t, "outsider cancels", cancel(d, "outsider"), "CancellerNotAllowed")
	eq(t, "consent used as cancellation", w.send("operator", "settlement", "cancel", d.terms,
		w.sign(w.domain.TermsHash(d.terms), "buyer")), "CancellerNotAllowed")
	// A bogus cancellation must leave the real settlement ID usable.
	fake := d
	fake.terms.Requester = w.addr("outsider")
	eq(t, "cancel of fake terms", cancel(fake, "outsider"), "")
	eq(t, "buyer cancels", cancel(d, "buyer"), "")
	eq(t, "cancel twice", cancel(d, "seller"), "AlreadyCancelled")
	eq(t, "settle after cancel", w.settle(d), "AlreadyCancelled")
	eq(t, "holdings", w.holdings(), untouched)
	d2 := w.deal("SET-043", "buyer", 7, 100_000)
	eq(t, "settle", w.settle(d2), "")
	eq(t, "cancel after settle", cancel(d2, "buyer"), "AlreadySettled")
}

func TestP3_02_IssuanceTransferAndRedemption(t *testing.T) {
	t.Parallel()
	w := newWorld(t, nil).fund()
	n := func(i int64) *big.Int { return big.NewInt(i) }
	eq(t, "issue over the limit", w.send("issuer", "cash", "issue", w.addr("buyer"), n(1e9-325_000+1)), "IssuanceLimit")
	eq(t, "issue to outsider", w.send("issuer", "cash", "issue", w.addr("outsider"), n(1)), "NotEligible")
	eq(t, "issue same invoice", w.send("issuer", "invoice", "issue", w.addr("seller"), n(7)), "AlreadyIssued")
	eq(t, "direct cash transfer", w.send("buyer", "cash", "transfer", w.addr("seller"), n(1)), "OnlySettlement")
	eq(t, "direct invoice transfer", w.send("seller", "invoice", "transferFrom", w.addr("seller"), w.addr("buyer"), n(7)), "OnlySettlement")
	eq(t, "redeem another's invoice", w.send("buyer", "invoice", "redeem", n(7)), "NotHolder")
	eq(t, "redeem too much", w.send("buyer", "cash", "redeem", n(125_001)), "ERC20InsufficientBalance")
	eq(t, "holdings", w.holdings(), untouched)
	w.must("admin", "policy", "setEligible", w.addr("buyer"), false)
	eq(t, "buyer lost eligibility", w.settle(w.deal("SET-042", "buyer", 7, 100_000)), "NotEligible")
	eq(t, "holdings", w.holdings(), untouched)
	eq(t, "redeem cash", w.send("buyer2", "cash", "redeem", n(200_000)), "")
	eq(t, "redeem invoice", w.send("seller", "invoice", "redeem", n(7)), "")
	eq(t, "issue a redeemed invoice", w.send("issuer", "invoice", "issue", w.addr("seller"), n(7)), "AlreadyIssued")
	eq(t, "supply", w.view("cash", "totalSupply").(*big.Int).Int64(), 125_000)
	eq(t, "swap the settlement contract", w.send("admin", "policy", "setSettlement", w.addr("outsider")), "AlreadySet")
	if _, err := chain.ID32("this identifier is longer than 32 bytes"); err == nil {
		t.Error("oversized id accepted")
	}
}
