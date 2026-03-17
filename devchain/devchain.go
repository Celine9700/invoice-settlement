// Package devchain deploys the fixture on geth's simulated beacon chain.
// Tests use the extra fixture_* JSON-RPC methods to mine, fork and
// accept blocks.
package devchain

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/eth/catalyst"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"

	"settlement/artifacts"
	"settlement/chain"
	"settlement/fixtures"
)

// Control is the fixture_* RPC namespace.
type Control struct {
	mu       sync.Mutex
	eth      *eth.Ethereum
	beacon   *catalyst.SimulatedBeacon
	accepted chain.Ref
}

func (c *Control) head() chain.Ref {
	h := c.eth.BlockChain().CurrentBlock()
	return chain.Ref{Height: h.Number.Uint64(), Hash: h.Hash()}
}

// Mine seals n blocks. Pending transactions go into the first that has room.
func (c *Control) Mine(n int) (chain.Ref, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if n < 1 || n > 1000 {
		return chain.Ref{}, errors.New("mine between 1 and 1000 blocks")
	}
	for range n {
		before := c.head()
		if c.beacon.Commit(); c.head() == before {
			return before, errors.New("block was not sealed")
		}
	}
	return c.head(), nil
}

// MineAt seals an empty block with this timestamp. The next block gets +1 s.
func (c *Control) MineAt(unix uint64) (chain.Ref, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.eth.BlockChain().CurrentBlock().Time
	if unix <= now || unix-now > 1<<32 {
		return c.head(), fmt.Errorf("time %d must be after %d", unix, now)
	}
	err := c.beacon.AdjustTime(time.Duration(unix-now) * time.Second)
	return c.head(), err
}

// Fork drops pending transactions and all blocks above height to simulate
// a competing branch winning. Set breakFinality to test a fork below the
// accepted block, which should never happen on a real network.
func (c *Control) Fork(height uint64, breakFinality bool) (chain.Ref, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if height < c.accepted.Height && !breakFinality {
		return c.head(), fmt.Errorf("height %d is below accepted height %d", height, c.accepted.Height)
	}
	b := c.eth.BlockChain().GetBlockByNumber(height)
	if b == nil {
		return c.head(), fmt.Errorf("no block %d", height)
	}
	if err := c.eth.TxPool().Sync(); err != nil {
		return c.head(), err
	}
	c.beacon.Rollback()
	if err := c.beacon.Fork(b.Hash()); err != nil {
		return c.head(), err
	}
	// The pool requeues transactions from dropped blocks. Clear those too.
	if err := c.eth.TxPool().Sync(); err != nil {
		return c.head(), err
	}
	c.beacon.Rollback()
	return c.head(), nil
}

// Accept is the explicit finality signal for a canonical block.
func (c *Control) Accept(height uint64) (chain.Ref, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h := c.eth.BlockChain().GetHeaderByNumber(height)
	if h == nil {
		return chain.Ref{}, fmt.Errorf("no block %d", height)
	}
	if height < c.accepted.Height {
		return chain.Ref{}, fmt.Errorf("already accepted height %d", c.accepted.Height)
	}
	c.accepted = chain.Ref{Height: height, Hash: h.Hash()}
	return c.accepted, nil
}

func (c *Control) Accepted() chain.Ref {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.accepted
}

type Chain struct {
	*Control
	node       *node.Node
	URL        string
	Deployment fixtures.Deployment
}

func (c *Chain) Close() error { return errors.Join(c.beacon.Stop(), c.node.Close()) }

const ether = 1_000_000_000_000_000_000

// Start launches the chain and deploys the fixture. S gets extra invoices
// starting at INV-1001, and B gets extraCash additional cents.
func Start(extra int, extraCash int64) (*Chain, error) {
	f := fixtures.Load()
	nc := node.DefaultConfig
	nc.DataDir, nc.IPCPath = "", ""
	nc.P2P = p2p.Config{NoDiscovery: true, MaxPeers: 0, ListenAddr: ""}
	nc.HTTPHost, nc.HTTPPort = "127.0.0.1", 0
	nc.AuthAddr, nc.AuthPort = "127.0.0.1", 0
	nc.HTTPModules = []string{"eth", "fixture"}
	stack, err := node.New(&nc)
	if err != nil {
		return nil, err
	}
	alloc := core.SystemContractAllocs()
	rich := new(big.Int).Mul(big.NewInt(1_000_000), big.NewInt(ether))
	for _, a := range f.Actors {
		alloc[a.Address()] = types.Account{Balance: rich}
	}
	ec := ethconfig.Defaults
	ec.Genesis = &core.Genesis{Config: Rules(), GasLimit: ec.Miner.GasCeil,
		Timestamp: uint64(f.Clock.Unix()), Alloc: alloc}
	ec.SyncMode = ethconfig.FullSync
	ec.TxPool.NoLocals = true
	ec.TxPool.AccountSlots, ec.TxPool.AccountQueue = 8192, 8192 // one relayer sends everything
	ec.TxPool.GlobalSlots, ec.TxPool.GlobalQueue = 16384, 16384
	ec.LogNoHistory = true
	ec.NoPruning = true // reconciliation reads balances at old heights
	ec.Miner.Recommit = time.Duration(math.MaxInt64)
	backend, err := eth.New(stack, &ec)
	if err != nil {
		stack.Close()
		return nil, err
	}
	ctl := &Control{eth: backend}
	stack.RegisterAPIs([]rpc.API{{Namespace: "fixture", Service: ctl}})
	if err := stack.Start(); err != nil {
		stack.Close()
		return nil, err
	}
	c := &Chain{Control: ctl, node: stack, URL: stack.HTTPEndpoint()}
	if ctl.beacon, err = catalyst.NewSimulatedBeacon(0, common.Address{}, backend); err != nil {
		stack.Close()
		return nil, err
	}
	if err := c.deploy(f, extra, extraCash); err != nil {
		return nil, errors.Join(err, c.Close())
	}
	return c, nil
}

func (c *Chain) deploy(f fixtures.Fixture, extra int, extraCash int64) error {
	d := &deployer{c: c, gas: 3_000_000}
	admin := f.Actor("A")
	roleApprover, roleOperator := Role("APPROVER"), Role("OPERATOR")
	limit := big.NewInt(math.MaxInt64)

	a := chain.Addresses{}
	a.Policy = d.create(admin, "Policy", admin.Address())
	a.Cash = d.create(admin, "TestCash", admin.Address(), admin.Address(), a.Policy, limit)
	a.Invoice = d.create(admin, "InvoiceToken", admin.Address(), admin.Address(), a.Policy, big.NewInt(1_000_000))
	a.Settlement = d.create(admin, "Settlement", admin.Address(), a.Cash, a.Invoice)
	d.call(admin, "Policy", a.Policy, "setSettlement", a.Settlement)
	for _, x := range f.Actors {
		if x.Is("approver") {
			d.call(admin, "Settlement", a.Settlement, "grantRole", roleApprover, x.Address())
		}
		if x.Is("dispatcher") {
			d.call(admin, "Settlement", a.Settlement, "grantRole", roleOperator, x.Address())
		}
		if x.Is("buyer") || x.Is("seller") {
			d.call(admin, "Policy", a.Policy, "setEligible", x.Address(), true)
			// The standing allowance only works here because Settlement
			// checks the holder's signature over the exact terms.
			d.call(x, "TestCash", a.Cash, "approve", a.Settlement, limit)
			d.call(x, "InvoiceToken", a.Invoice, "setApprovalForAll", a.Settlement, true)
		}
	}
	dep := fixtures.Deployment{Network: f.Network, ChainID: f.ChainID, Contracts: a,
		Cash: map[string]string{}, Invoices: map[string]string{}}
	for alias, s := range f.OpeningCash {
		cents, ok := new(big.Int).SetString(s, 10)
		if !ok {
			return fmt.Errorf("opening cash %q", s)
		}
		if alias == "B" {
			cents.Add(cents, big.NewInt(extraCash))
		}
		dep.Cash[alias] = cents.String()
		if cents.Sign() > 0 {
			d.call(admin, "TestCash", a.Cash, "issue", f.Actor(alias).Address(), cents)
		}
	}
	for inv, alias := range f.OpeningInvoices {
		dep.Invoices[inv] = alias
	}
	for i := range extra {
		dep.Invoices[fixtures.InvoiceName(int64(1001+i))] = "S"
	}
	d.gas = 200_000
	for inv, alias := range dep.Invoices {
		n, err := fixtures.InvoiceNumber(inv)
		if err != nil {
			return err
		}
		d.call(admin, "InvoiceToken", a.Invoice, "issue", f.Actor(alias).Address(), big.NewInt(n))
	}
	if err := d.finish(); err != nil {
		return err
	}
	dep.Opening = c.head()
	c.accepted = dep.Opening
	c.Deployment = dep
	return nil
}

// Role is the on-chain identifier of a named role.
func Role(name string) (r [32]byte) {
	copy(r[:], crypto.Keccak256([]byte(name)))
	return r
}

type deployer struct {
	c      *Chain
	gas    uint64
	nonces map[common.Address]uint64
	sent   []common.Hash
	err    error
}

func (d *deployer) send(from fixtures.Actor, to *common.Address, data []byte) (common.Address, uint64) {
	if d.err != nil {
		return common.Address{}, 0
	}
	if d.nonces == nil {
		d.nonces = map[common.Address]uint64{}
	}
	nonce := d.nonces[from.Address()]
	tx, err := SignTx(from.Key(), d.c.eth.BlockChain().Config().ChainID, nonce, to, d.gas, data)
	if err == nil {
		err = d.c.eth.TxPool().Add([]*types.Transaction{tx}, true)[0]
	}
	if err != nil {
		d.err = fmt.Errorf("fixture transaction from %s: %w", from.Alias, err)
		return common.Address{}, 0
	}
	d.nonces[from.Address()]++
	d.sent = append(d.sent, tx.Hash())
	return from.Address(), nonce
}

func (d *deployer) create(from fixtures.Actor, name string, args ...any) common.Address {
	art := artifacts.Load(name)
	in, err := art.ABI.Pack("", args...)
	if err != nil {
		d.err = errors.Join(d.err, err)
	}
	addr, nonce := d.send(from, nil, slices.Concat(art.Bytecode, in))
	return crypto.CreateAddress(addr, nonce)
}

func (d *deployer) call(from fixtures.Actor, name string, to common.Address, method string, args ...any) {
	in, err := artifacts.Load(name).ABI.Pack(method, args...)
	if err != nil {
		d.err = errors.Join(d.err, err)
	}
	d.send(from, &to, in)
}

// finish mines until every fixture transaction is in and has succeeded.
func (d *deployer) finish() error {
	if d.err != nil {
		return d.err
	}
	bc := d.c.eth.BlockChain()
	for done := 0; done < len(d.sent); {
		if _, err := d.c.Mine(1); err != nil {
			return err
		}
		receipts := bc.GetReceiptsByHash(bc.CurrentBlock().Hash())
		if len(receipts) == 0 {
			return fmt.Errorf("only %d of %d fixture transactions were mined", done, len(d.sent))
		}
		for _, r := range receipts {
			if r.Status != types.ReceiptStatusSuccessful {
				return fmt.Errorf("fixture transaction %s reverted", r.TxHash)
			}
		}
		done += len(receipts)
	}
	return nil
}

// SignTx builds a dynamic-fee transaction with fixture gas prices.
func SignTx(key *ecdsa.PrivateKey, chainID *big.Int, nonce uint64, to *common.Address, gas uint64, data []byte) (*types.Transaction, error) {
	return types.SignNewTx(key, types.LatestSignerForChainID(chainID), &types.DynamicFeeTx{ChainID: chainID,
		Nonce: nonce, GasTipCap: big.NewInt(params.GWei), GasFeeCap: big.NewInt(100 * params.GWei),
		Gas: gas, To: to, Data: data})
}

// Client drives the fixture_* methods of a chain in another process.
type Client struct{ c *rpc.Client }

func DialControl(ctx context.Context, url string) (*Client, error) {
	c, err := rpc.DialContext(ctx, url)
	return &Client{c}, err
}

func (c *Client) Close() { c.c.Close() }

func (c *Client) call(ctx context.Context, m string, args ...any) (r chain.Ref, err error) {
	err = c.c.CallContext(ctx, &r, "fixture_"+m, args...)
	return r, err
}

func (c *Client) Mine(ctx context.Context, n int) (chain.Ref, error) { return c.call(ctx, "mine", n) }
func (c *Client) MineAt(ctx context.Context, unix int64) (chain.Ref, error) {
	return c.call(ctx, "mineAt", unix)
}
func (c *Client) Fork(ctx context.Context, h uint64, breakFinality bool) (chain.Ref, error) {
	return c.call(ctx, "fork", h, breakFinality)
}
func (c *Client) Accept(ctx context.Context, h uint64) (chain.Ref, error) {
	return c.call(ctx, "accept", h)
}

// Rules pins the chain to Osaka. By default geth enables experimental
// forks in development, which can change gas costs between runs.
func Rules() *params.ChainConfig {
	c := *params.AllDevChainProtocolChanges
	c.AmsterdamTime, c.BogotaTime = nil, nil
	return &c
}
