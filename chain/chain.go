package chain

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"

	"settlement/artifacts"
)

type Ref struct {
	Height uint64      `json:"height"`
	Hash   common.Hash `json:"hash"`
}

// Event holds a Settled or Cancelled log before the service checks its values.
type Event struct {
	TxHash       common.Hash
	LogIndex     uint
	Kind         string // "settled" or "cancelled"
	SettlementID string
	TermsHash    common.Hash
	Buyer        common.Address
	Seller       common.Address
	InvoiceID    *big.Int
	CashCents    *big.Int
}

type Receipt struct {
	TxHash common.Hash
	OK     bool
}

type Block struct {
	Ref
	Parent   common.Hash
	Time     uint64
	Receipts []Receipt
	Events   []Event
}

// Holding requests one balance. Leave Invoice nil for test cash.
type Holding struct {
	Owner   common.Address
	Invoice *big.Int
}

// Chain gives the service a single way to read and update the ledger.
// RPC talks to a node. Fixture replays a script.
type Chain interface {
	// Head returns the newest block's reference and timestamp.
	Head(ctx context.Context) (Ref, uint64, error)
	// Accepted reports the block the fixture marked final, regardless of its depth.
	Accepted(ctx context.Context) (Ref, error)
	// Block returns ErrNotFound above the head.
	Block(ctx context.Context, height uint64) (Block, error)
	// Known reports whether the node has the transaction, mined or pending.
	Known(ctx context.Context, tx common.Hash) (bool, error)
	Send(ctx context.Context, raw []byte) error
	Nonce(ctx context.Context, a common.Address) (uint64, error)
	// DryRun returns the revert reason, or "" if the call would succeed.
	// Zero height means the head.
	DryRun(ctx context.Context, from common.Address, data []byte, height uint64) (string, error)
	Balances(ctx context.Context, at common.Hash, q []Holding) ([]*big.Int, error)
}

// Addresses of the deployed contracts.
type Addresses struct {
	Policy     common.Address `json:"policy"`
	Cash       common.Address `json:"cash"`
	Invoice    common.Address `json:"invoice"`
	Settlement common.Address `json:"settlement"`
}

type RPC struct {
	c    *rpc.Client
	eth  *ethclient.Client
	addr Addresses
}

var _ Chain = (*RPC)(nil)

// Dial checks that the node reports the expected chain ID.
func Dial(ctx context.Context, url string, a Addresses, chainID int64) (*RPC, error) {
	c, err := rpc.DialContext(ctx, url)
	if err != nil {
		return nil, err
	}
	r := &RPC{c: c, eth: ethclient.NewClient(c), addr: a}
	id, err := r.eth.ChainID(ctx)
	if err != nil {
		c.Close()
		return nil, err
	}
	if !id.IsInt64() || id.Int64() != chainID {
		c.Close()
		return nil, fmt.Errorf("node reports chain %s, expected %d", id, chainID)
	}
	return r, nil
}

func (r *RPC) Close() { r.c.Close() }

func (r *RPC) Head(ctx context.Context) (Ref, uint64, error) {
	h, err := r.eth.HeaderByNumber(ctx, nil)
	if err != nil {
		return Ref{}, 0, err
	}
	return Ref{h.Number.Uint64(), h.Hash()}, h.Time, nil
}

func (r *RPC) Accepted(ctx context.Context) (Ref, error) {
	var ref Ref
	err := r.c.CallContext(ctx, &ref, "fixture_accepted")
	return ref, err
}

func (r *RPC) Block(ctx context.Context, height uint64) (Block, error) {
	h, err := r.eth.HeaderByNumber(ctx, new(big.Int).SetUint64(height))
	if errors.Is(err, ethereum.NotFound) {
		return Block{}, ErrNotFound
	}
	if err != nil {
		return Block{}, err
	}
	b := Block{Ref: Ref{height, h.Hash()}, Parent: h.ParentHash, Time: h.Time}
	// Use the hash so the header and receipts come from the same fork.
	receipts, err := r.eth.BlockReceipts(ctx, rpc.BlockNumberOrHashWithHash(b.Hash, false))
	if err != nil {
		return Block{}, fmt.Errorf("receipts of block %d: %w", height, err)
	}
	for _, rc := range receipts {
		b.Receipts = append(b.Receipts, Receipt{rc.TxHash, rc.Status == types.ReceiptStatusSuccessful})
		for _, l := range rc.Logs {
			if l.Address != r.addr.Settlement {
				continue
			}
			e, ok, err := decode(l)
			if err != nil {
				return Block{}, err
			}
			if ok {
				b.Events = append(b.Events, e)
			}
		}
	}
	return b, nil
}

func decode(l *types.Log) (Event, bool, error) {
	if len(l.Topics) != 3 {
		return Event{}, false, nil // ignore unrelated logs such as role changes
	}
	e := Event{TxHash: l.TxHash, LogIndex: l.Index, SettlementID: idString(l.Topics[1]), TermsHash: l.Topics[2]}
	switch l.Topics[0] {
	case settlementABI.Events["Settled"].ID:
		v, err := settlementABI.Unpack("Settled", l.Data)
		if err != nil {
			return Event{}, false, err
		}
		e.Kind = "settled"
		e.Buyer, e.Seller = v[0].(common.Address), v[1].(common.Address)
		e.InvoiceID, e.CashCents = v[2].(*big.Int), v[3].(*big.Int)
	case settlementABI.Events["Cancelled"].ID:
		e.Kind = "cancelled"
	default:
		return Event{}, false, nil
	}
	return e, true, nil
}

func (r *RPC) Known(ctx context.Context, tx common.Hash) (bool, error) {
	_, _, err := r.eth.TransactionByHash(ctx, tx)
	if errors.Is(err, ethereum.NotFound) {
		return false, nil
	}
	return err == nil, err
}

func (r *RPC) Send(ctx context.Context, raw []byte) error {
	return r.c.CallContext(ctx, nil, "eth_sendRawTransaction", hexutil.Encode(raw))
}

func (r *RPC) Nonce(ctx context.Context, a common.Address) (uint64, error) {
	return r.eth.PendingNonceAt(ctx, a)
}

func (r *RPC) DryRun(ctx context.Context, from common.Address, data []byte, height uint64) (string, error) {
	var at *big.Int
	if height > 0 {
		at = new(big.Int).SetUint64(height)
	}
	_, err := r.eth.CallContract(ctx, ethereum.CallMsg{From: from, To: &r.addr.Settlement, Data: data}, at)
	if err == nil {
		return "", nil
	}
	var de rpc.DataError
	if errors.As(err, &de) {
		if s, ok := de.ErrorData().(string); ok {
			return RevertName(common.FromHex(s)), nil
		}
	}
	return "", err
}

var (
	cashABI    = artifacts.Load("TestCash").ABI
	invoiceABI = artifacts.Load("InvoiceToken").ABI
)

// Balances reads at a block hash, so every answer is from the same state.
func (r *RPC) Balances(ctx context.Context, at common.Hash, q []Holding) ([]*big.Int, error) {
	out := make([]*big.Int, len(q))
	for start := 0; start < len(q); start += 500 {
		part := q[start:min(start+500, len(q))]
		batch, results := make([]rpc.BatchElem, len(part)), make([]hexutil.Bytes, len(part))
		for i, h := range part {
			to := r.addr.Cash
			data, err := cashABI.Pack("balanceOf", h.Owner)
			if h.Invoice != nil {
				to = r.addr.Invoice
				data, err = invoiceABI.Pack("ownerOf", h.Invoice)
			}
			if err != nil {
				return nil, err
			}
			batch[i] = rpc.BatchElem{Method: "eth_call", Result: &results[i], Args: []any{
				map[string]any{"to": to, "data": hexutil.Bytes(data)}, map[string]any{"blockHash": at}}}
		}
		if err := r.c.BatchCallContext(ctx, batch); err != nil {
			return nil, err
		}
		for i, h := range part {
			units, err := units(batch[i].Error, results[i], h)
			if err != nil {
				return nil, err
			}
			out[start+i] = units
		}
	}
	return out, nil
}

func units(callErr error, res []byte, h Holding) (*big.Int, error) {
	if callErr != nil {
		// A redeemed invoice has no owner, so ownerOf reverts.
		var de rpc.DataError
		if h.Invoice != nil && errors.As(callErr, &de) && de.ErrorData() != nil {
			return new(big.Int), nil
		}
		return nil, callErr
	}
	if len(res) != 32 {
		return nil, fmt.Errorf("balance call returned %d bytes", len(res))
	}
	if h.Invoice == nil {
		return new(big.Int).SetBytes(res), nil
	}
	if common.BytesToAddress(res) == h.Owner {
		return big.NewInt(1), nil
	}
	return new(big.Int), nil
}
