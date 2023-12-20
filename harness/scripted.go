package harness

import (
	"context"
	"math/big"
	"net/http/httptest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/jackc/pgx/v5/pgxpool"

	"settlement/chain"
	"settlement/fixtures"
	"settlement/service"
)

// Scripted runs the service in this process with a scripted ledger.
// Nothing moves until the test calls Tick.
type Scripted struct {
	*Lab
	Fix *chain.Fixture
	Svc *service.Service
	srv *httptest.Server
}

func NewScripted(ctx context.Context, pg *Postgres) (*Scripted, error) {
	dsn, err := pg.NewDB(ctx)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}
	f := fixtures.Load()
	x := &Scripted{Fix: chain.NewFixture(chain.Ref{Height: 100, Hash: common.HexToHash("0x100")}, uint64(f.Clock.Unix()))}
	dep := fixtures.Deployment{Network: "scripted", ChainID: f.ChainID, Opening: x.Fix.Finalized,
		Contracts: chain.Addresses{Settlement: common.HexToAddress("0x5e77")}, Cash: f.OpeningCash, Invoices: f.OpeningInvoices}
	if x.Svc, err = service.New(ctx, pool, x.Fix, dep); err != nil {
		pool.Close()
		return nil, err
	}
	x.srv = httptest.NewServer(x.Svc.Handler())
	x.Lab = &Lab{PG: pg, DSN: dsn, Pool: pool, API: x.srv.URL, Deployment: dep, http: x.srv.Client()}
	x.Lab.http.Timeout = 10 * time.Second
	return x, nil
}

func (x *Scripted) Close() {
	x.srv.Close()
	x.Pool.Close()
}

// Settled is the receipt and event a correct contract would emit for the most
// recently submitted transaction.
func (x *Scripted) Settled(id string, d Draft) (chain.Receipt, chain.Event, error) {
	var tx types.Transaction
	if err := tx.UnmarshalBinary(x.Fix.Sent[len(x.Fix.Sent)-1]); err != nil {
		return chain.Receipt{}, chain.Event{}, err
	}
	var hash []byte
	if err := x.Pool.QueryRow(context.Background(), `SELECT terms_hash FROM instructions WHERE id=$1`, id).Scan(&hash); err != nil {
		return chain.Receipt{}, chain.Event{}, err
	}
	f := fixtures.Load()
	n, err := fixtures.InvoiceNumber(d.Invoice)
	if err != nil {
		return chain.Receipt{}, chain.Event{}, err
	}
	cents, _ := new(big.Int).SetString(d.CashCents, 10)
	return chain.Receipt{TxHash: tx.Hash(), OK: true}, chain.Event{TxHash: tx.Hash(), Kind: "settled", SettlementID: id,
		TermsHash: common.BytesToHash(hash), Buyer: f.Actor(d.Buyer).Address(), Seller: f.Actor(d.Seller).Address(),
		InvoiceID: big.NewInt(n), CashCents: cents}, nil
}
