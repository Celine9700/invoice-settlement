package contracts_test

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/rpc"

	"settlement/artifacts"
	"settlement/chain"
	"settlement/devchain"
)

const (
	opening = uint64(1893495600) // 2030-01-01T11:00:00Z
	expiry  = opening + 3600
)

var ctx = context.Background()

// world gives each role its own key on a simulated ledger. Here the
// admin, issuer and operator use separate accounts.
type world struct {
	t       testing.TB
	b       *simulated.Backend
	keys    map[string]*ecdsa.PrivateKey
	names   map[common.Address]string
	at      map[string]common.Address
	kind    map[string]string // contract alias to artifact
	domain  chain.Domain
	serial  int
	settled map[string]int
}

func newWorld(t testing.TB, hostile *uint8) *world {
	t.Helper()
	w := &world{t: t, keys: map[string]*ecdsa.PrivateKey{}, names: map[common.Address]string{}, settled: map[string]int{},
		at: map[string]common.Address{}, kind: map[string]string{"policy": "Policy", "cash": "TestCash", "invoice": "InvoiceToken", "settlement": "Settlement"}}
	alloc := types.GenesisAlloc{}
	for _, n := range []string{"admin", "issuer", "operator", "approver", "approver2", "requester", "buyer", "buyer2", "seller", "outsider"} {
		k, err := crypto.ToECDSA(crypto.Keccak256([]byte("contract-test/" + n)))
		if err != nil {
			t.Fatal(err)
		}
		a := crypto.PubkeyToAddress(k.PublicKey)
		w.keys[n], w.names[a] = k, n
		alloc[a] = types.Account{Balance: new(big.Int).Lsh(big.NewInt(1), 90)}
	}
	w.b = simulated.NewBackend(alloc, func(_ *node.Config, c *ethconfig.Config) {
		c.Genesis.Timestamp, c.Genesis.Config = opening, devchain.Rules()
	})
	t.Cleanup(func() { w.b.Close() })

	big1e9 := big.NewInt(1e9)
	w.create("policy", w.addr("admin"))
	if hostile == nil {
		w.create("cash", w.addr("admin"), w.addr("issuer"), w.at["policy"], big1e9)
	} else {
		w.kind["cash"] = "HostileCash"
		w.create("cash", *hostile)
	}
	w.create("invoice", w.addr("admin"), w.addr("issuer"), w.at["policy"], big.NewInt(100))
	w.create("settlement", w.addr("admin"), w.at["cash"], w.at["invoice"])
	w.domain = chain.Domain{ChainID: big.NewInt(1337), Contract: w.at["settlement"]}
	w.must("admin", "policy", "setSettlement", w.at["settlement"])
	w.must("admin", "settlement", "grantRole", devchain.Role("OPERATOR"), w.addr("operator"))
	for _, a := range []string{"approver", "approver2"} {
		w.must("admin", "settlement", "grantRole", devchain.Role("APPROVER"), w.addr(a))
	}
	for _, h := range []string{"buyer", "buyer2", "seller"} {
		w.must("admin", "policy", "setEligible", w.addr(h), true)
		w.must(h, "invoice", "setApprovalForAll", w.at["settlement"], true)
		if hostile == nil {
			w.must(h, "cash", "approve", w.at["settlement"], big1e9)
		}
	}
	return w
}

// fund gives the buyers 125,000 and 200,000 cents respectively.
// The seller starts with invoice 7.
func (w *world) fund() *world {
	w.must("issuer", "cash", "issue", w.addr("buyer"), big.NewInt(125_000))
	w.must("issuer", "cash", "issue", w.addr("buyer2"), big.NewInt(200_000))
	w.must("issuer", "invoice", "issue", w.addr("seller"), big.NewInt(7))
	return w
}

func (w *world) addr(name string) common.Address {
	return crypto.PubkeyToAddress(w.keys[name].PublicKey)
}

func (w *world) create(alias string, args ...any) {
	w.t.Helper()
	c := artifacts.Load(w.kind[alias])
	in, err := c.ABI.Pack("", args...)
	if err != nil {
		w.t.Fatal(err)
	}
	r := w.mine("admin", nil, slices.Concat(c.Bytecode, in))
	if r.Status != 1 {
		w.t.Fatalf("deploying %s reverted", alias)
	}
	w.at[alias] = r.ContractAddress
}

func (w *world) mine(from string, to *common.Address, data []byte) *types.Receipt {
	w.t.Helper()
	n, err := w.b.Client().PendingNonceAt(ctx, w.addr(from))
	if err != nil {
		w.t.Fatal(err)
	}
	tx, err := devchain.SignTx(w.keys[from], big.NewInt(1337), n, to, 5_000_000, data)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.b.Client().SendTransaction(ctx, tx); err != nil {
		w.t.Fatal(err)
	}
	w.b.Commit()
	r, err := w.b.Client().TransactionReceipt(ctx, tx.Hash())
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

// send returns the contract's custom error name or an empty string on success.
// First simulate the call with eth_call, then mine the transaction so we can
// check the actual state change. Both attempts must agree.
func (w *world) send(from, contract, method string, args ...any) string {
	w.t.Helper()
	data, err := artifacts.Load(w.kind[contract]).ABI.Pack(method, args...)
	if err != nil {
		w.t.Fatal(err)
	}
	to := w.at[contract]
	// Pending state has the timestamp of the next block, which is where the
	// transaction will run.
	_, err = w.b.Client().PendingCallContract(ctx, ethereum.CallMsg{From: w.addr(from), To: &to, Data: data})
	reason := ""
	if err != nil {
		var de rpc.DataError
		if !errors.As(err, &de) {
			w.t.Fatalf("%s.%s: %v", contract, method, err)
		}
		s, _ := de.ErrorData().(string)
		reason = chain.RevertName(common.FromHex(s))
	}
	r := w.mine(from, &to, data)
	if (r.Status == 1) != (reason == "") {
		w.t.Fatalf("%s.%s: receipt status %d but dry run said %q", contract, method, r.Status, reason)
	}
	for _, l := range r.Logs {
		if l.Address == w.at["settlement"] && l.Topics[0] == artifacts.Load("Settlement").ABI.Events["Settled"].ID {
			w.settled[l.Topics[1].Hex()]++
		}
	}
	return reason
}

func (w *world) must(from, contract, method string, args ...any) {
	w.t.Helper()
	if r := w.send(from, contract, method, args...); r != "" {
		w.t.Fatalf("%s.%s by %s reverted: %s", contract, method, from, r)
	}
}

func (w *world) view(contract, method string, args ...any) any {
	w.t.Helper()
	a := artifacts.Load(w.kind[contract]).ABI
	data, err := a.Pack(method, args...)
	if err != nil {
		w.t.Fatal(err)
	}
	to := w.at[contract]
	out, err := w.b.Client().CallContract(ctx, ethereum.CallMsg{To: &to, Data: data}, nil)
	if err != nil {
		return nil // ownerOf reverts if the invoice is missing
	}
	v, err := a.Unpack(method, out)
	if err != nil {
		w.t.Fatal(err)
	}
	return v[0]
}

func (w *world) cash(name string) int64 {
	w.t.Helper()
	return w.view("cash", "balanceOf", w.addr(name)).(*big.Int).Int64()
}

func (w *world) owner(invoice int64) string {
	a, _ := w.view("invoice", "ownerOf", big.NewInt(invoice)).(common.Address)
	return w.names[a]
}

func (w *world) now() uint64 {
	h, err := w.b.Client().HeaderByNumber(ctx, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	return h.Time
}

// nextBlockAt arranges for the next mined transaction to run at this time.
func (w *world) nextBlockAt(unix uint64) {
	w.t.Helper()
	if err := w.b.AdjustTime(time.Duration(unix-1-w.now()) * time.Second); err != nil {
		w.t.Fatal(err)
	}
}

// deal is a set of terms plus who signs them. Tests change one thing at a time.
type deal struct {
	terms                   chain.Terms
	buyer, seller, approver string // signing key names, "" for no signature
	domain                  chain.Domain
}

func (w *world) deal(id, buyer string, invoice, cents int64) deal {
	id32, err := chain.ID32(id)
	if err != nil {
		w.t.Fatal(err)
	}
	return deal{domain: w.domain, buyer: buyer, seller: "seller", approver: "approver", terms: chain.Terms{SettlementId: id32,
		Requester: w.addr("requester"), Buyer: w.addr(buyer), Seller: w.addr("seller"),
		InvoiceId: big.NewInt(invoice), CashCents: big.NewInt(cents), ExpiresAt: expiry}}
}

func (w *world) sign(digest common.Hash, who string) []byte {
	if who == "" {
		return []byte{}
	}
	sig, err := chain.Sign(digest, w.keys[who])
	if err != nil {
		w.t.Fatal(err)
	}
	return sig
}

func (w *world) settleAs(from string, d deal) string {
	w.t.Helper()
	h := d.domain.TermsHash(d.terms)
	return w.send(from, "settlement", "settle", d.terms, w.sign(h, d.buyer), w.sign(h, d.seller), w.sign(h, d.approver))
}

func (w *world) settle(d deal) string { w.t.Helper(); return w.settleAs("operator", d) }

func (w *world) holdings() string {
	return fmt.Sprintf("buyer %d, buyer2 %d, seller %d, invoice 7 with %s", w.cash("buyer"), w.cash("buyer2"), w.cash("seller"), w.owner(7))
}

func eq[T comparable](t testing.TB, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func repoFile(parts ...string) string {
	return filepath.Join(append([]string{"..", ".."}, parts...)...)
}

func recordSeed(t testing.TB, name string, seed uint64) {
	f, err := os.OpenFile(repoFile("results", "failing-seeds.txt"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Logf("could not keep the seed: %v", err)
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s SEED=%d\n", name, seed)
}
