package service

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"settlement/chain"
	"settlement/db"
	"settlement/fixtures"
)

type Service struct {
	pool    *pgxpool.Pool
	chain   chain.Chain
	fx      fixtures.Fixture
	dep     fixtures.Deployment
	domain  chain.Domain
	byAddr  map[common.Address]string
	batch   int // blocks indexed per transaction
	failure string
	// Recheck sets how long the dispatcher waits before asking the node
	// about a sent transaction that hasn't appeared yet.
	Recheck time.Duration
}

// New applies migrations and records opening balances. If the database
// already has different opening balances, startup fails.
func New(ctx context.Context, pool *pgxpool.Pool, c chain.Chain, dep fixtures.Deployment) (*Service, error) {
	s := &Service{pool: pool, chain: c, fx: fixtures.Load(), dep: dep, batch: 64, Recheck: 5 * time.Second,
		domain: chain.Domain{ChainID: big.NewInt(dep.ChainID), Contract: dep.Contracts.Settlement},
		byAddr: map[common.Address]string{}, failure: os.Getenv("FAILPOINT")}
	for _, a := range s.fx.Actors {
		s.byAddr[a.Address()] = a.Alias
	}
	if err := db.Migrate(ctx, pool); err != nil {
		return nil, err
	}
	return s, s.seedOpening(ctx)
}

func (s *Service) seedOpening(ctx context.Context) error {
	var rows [][]any
	for owner, v := range s.dep.Cash {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return fmt.Errorf("opening cash of %s: %w", owner, err)
		}
		rows = append(rows, []any{owner, cashAsset, n})
	}
	for inv, owner := range s.dep.Invoices {
		if _, err := fixtures.InvoiceNumber(inv); err != nil {
			return err
		}
		rows = append(rows, []any{owner, inv, int64(1)})
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `LOCK TABLE opening_positions IN EXCLUSIVE MODE`); err != nil {
			return err
		}
		var have int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM opening_positions`).Scan(&have); err != nil {
			return err
		}
		if have == 0 {
			_, err := tx.CopyFrom(ctx, pgx.Identifier{"opening_positions"}, []string{"owner", "asset", "units"}, pgx.CopyFromRows(rows))
			return err
		}
		if have != len(rows) {
			return fmt.Errorf("database has %d opening positions, deployment has %d", have, len(rows))
		}
		for _, r := range rows {
			var same bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM opening_positions WHERE owner=$1 AND asset=$2 AND units=$3)`, r...).Scan(&same); err != nil {
				return err
			}
			if !same {
				return fmt.Errorf("opening position of %v in %v differs from the database", r[0], r[1])
			}
		}
		return nil
	})
}

// failpoint pauses the service so a test can kill it at a specific step.
// An armed failpoint never returns. Only tests and the demo set FAILPOINT.
func (s *Service) failpoint(name string) {
	if s.failure == name {
		fmt.Println("FAILPOINT " + name)
		select {}
	}
}

type instruction struct {
	ID          string
	Institution string
	Requester   string
	terms
	TermsHash common.Hash
	State     string
	Reason    string
}

func load(ctx context.Context, tx pgx.Tx, id string, forUpdate bool) (instruction, error) {
	q := `SELECT id, institution, requester, buyer, seller, invoice, cash_cents, expires_at, terms_hash, state, coalesce(reason,'')
		FROM instructions WHERE id = $1`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	var i instruction
	var h []byte
	err := tx.QueryRow(ctx, q, id).Scan(&i.ID, &i.Institution, &i.Requester, &i.Buyer, &i.Seller, &i.Invoice, &i.Cents, &i.ExpiresAt, &h, &i.State, &i.Reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return i, chain.ErrNotFound
	}
	if err != nil {
		return i, err
	}
	i.TermsHash = common.BytesToHash(h)
	i.ExpiresAt = i.ExpiresAt.UTC()
	i.InvoiceNo, err = fixtures.InvoiceNumber(i.Invoice)
	return i, err
}

// setState moves a locked instruction and appends to its history.
func setState(ctx context.Context, tx pgx.Tx, id, state, reason, note string) error {
	if _, err := tx.Exec(ctx, `UPDATE instructions SET state=$2, reason=nullif($3,'') WHERE id=$1`, id, state, reason); err != nil {
		return err
	}
	return addHistory(ctx, tx, id, state, note)
}

func addHistory(ctx context.Context, tx pgx.Tx, id, state, note string) error {
	_, err := tx.Exec(ctx, `INSERT INTO history (instruction_id, state, note) VALUES ($1,$2,$3)`, id, state, note)
	return err
}
