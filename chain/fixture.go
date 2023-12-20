package chain

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// Fixture replays a script without running a node. Tests can edit the
// results to simulate logs that a correct contract would never emit.
// Don't edit the fixture while another goroutine is using it.
type Fixture struct {
	Blocks     []Block // Blocks[0] is the opening block
	Finalized  Ref
	NextNonce  uint64
	Pool       map[common.Hash]bool
	Sent       [][]byte
	Revert     string
	BalanceFor func(Holding) *big.Int
}

var _ Chain = (*Fixture)(nil)

func NewFixture(opening Ref, unix uint64) *Fixture {
	return &Fixture{Blocks: []Block{{Ref: opening, Time: unix}}, Finalized: opening, Pool: map[common.Hash]bool{},
		BalanceFor: func(Holding) *big.Int { return new(big.Int) }}
}

// Add appends a block. The salt separates branches at the same height.
func (f *Fixture) Add(salt string, receipts []Receipt, events ...Event) Ref {
	p := f.Blocks[len(f.Blocks)-1]
	ref := Ref{p.Height + 1, crypto.Keccak256Hash(p.Hash[:], []byte(salt))}
	f.Blocks = append(f.Blocks, Block{Ref: ref, Parent: p.Hash, Time: p.Time + 1, Receipts: receipts, Events: events})
	return ref
}

func (f *Fixture) Head(context.Context) (Ref, uint64, error) {
	b := f.Blocks[len(f.Blocks)-1]
	return b.Ref, b.Time, nil
}

func (f *Fixture) Accepted(context.Context) (Ref, error) { return f.Finalized, nil }

func (f *Fixture) Block(_ context.Context, height uint64) (Block, error) {
	for _, b := range f.Blocks {
		if b.Height == height {
			return b, nil
		}
	}
	return Block{}, ErrNotFound
}

func (f *Fixture) Known(_ context.Context, tx common.Hash) (bool, error) { return f.Pool[tx], nil }

func (f *Fixture) Send(_ context.Context, raw []byte) error {
	f.Sent = append(f.Sent, raw)
	f.Pool[crypto.Keccak256Hash(raw)] = true
	return nil
}

func (f *Fixture) Nonce(context.Context, common.Address) (uint64, error) { return f.NextNonce, nil }

func (f *Fixture) DryRun(context.Context, common.Address, []byte, uint64) (string, error) {
	return f.Revert, nil
}

func (f *Fixture) Balances(_ context.Context, _ common.Hash, q []Holding) ([]*big.Int, error) {
	out := make([]*big.Int, len(q))
	for i, h := range q {
		out[i] = f.BalanceFor(h)
	}
	return out, nil
}
