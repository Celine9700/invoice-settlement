package service

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"

	"settlement/chain"
	"settlement/fixtures"
)

// Position compares one owner's balance for one asset at an accepted block.
// Decimal strings let us report even a faulty balance that exceeds int64.
type Position struct {
	Owner      string `json:"owner"`
	Asset      string `json:"asset"`
	Expected   string `json:"expected"`
	Observed   string `json:"observed"`
	Difference string `json:"difference"` // observed minus expected
}

type Report struct {
	Height        uint64     `json:"height"`
	BlockHash     string     `json:"blockHash"`
	Rows          []Position `json:"rows"`
	Differences   int        `json:"differences"`
	LedgerSettled int        `json:"journalEntries"`
	Unresolved    []string   `json:"unresolved,omitempty"`
	Balanced      bool       `json:"balanced"`
}

// Reconcile checks opening balances plus journal entries against the chain
// at the same accepted height. Use zero for the latest. This is read-only.
func (s *Service) Reconcile(ctx context.Context, height uint64) (*Report, error) {
	rep := &Report{Rows: []Position{}}
	var hash []byte
	expected := map[[2]string]int64{}
	owners, invoices := map[string]bool{}, map[string]bool{}
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, s.pool, opts, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT height, hash FROM (
				SELECT height, hash FROM blocks WHERE status='accepted' UNION ALL SELECT $2::bigint, $3::bytea) b
			WHERE $1::bigint = 0 OR height = $1 ORDER BY height DESC LIMIT 1`,
			int64(height), int64(s.dep.Opening.Height), s.dep.Opening.Hash.Bytes()).Scan(&rep.Height, &hash)
		if errors.Is(err, pgx.ErrNoRows) {
			return chain.ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM journal_entries WHERE height<=$1`, rep.Height).Scan(&rep.LedgerSettled); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT owner, asset, sum(units)::bigint FROM (
				SELECT owner, asset, units FROM opening_positions
				UNION ALL
				SELECT l.owner, l.asset, l.units FROM journal_lines l JOIN journal_entries e USING (settlement_id) WHERE e.height<=$1
			) x GROUP BY owner, asset`, rep.Height)
		if err != nil {
			return err
		}
		var k [2]string
		var n int64
		if _, err = pgx.ForEachRow(rows, []any{&k[0], &k[1], &n}, func() error {
			expected[k] = n
			if k[1] != cashAsset {
				invoices[k[1]] = true
			}
			return nil
		}); err != nil {
			return err
		}
		rep.Unresolved, err = collect[string](ctx, tx, `
			SELECT kind || ': ' || detail FROM exceptions WHERE resolved_at IS NULL
			UNION ALL
			SELECT e.settlement_id || ': accepted event not posted' FROM events e
			  JOIN blocks b ON b.network=e.network AND b.hash=e.block_hash AND b.status='accepted' AND b.height<=$1
			 WHERE e.kind='settled' AND NOT EXISTS (SELECT 1 FROM journal_entries j WHERE j.settlement_id=e.settlement_id)`, rep.Height)
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, a := range s.fx.Actors {
		if a.Is("buyer") || a.Is("seller") {
			owners[a.Alias] = true
		}
	}
	if err := s.compare(ctx, rep, common.BytesToHash(hash), expected, owners, invoices); err != nil {
		return nil, err
	}
	rep.BlockHash = hexBytes(hash)
	rep.Balanced = rep.Differences == 0 && len(rep.Unresolved) == 0
	return rep, nil
}

// compare checks every known holder. Policy restricts transfers to that set.
// A transfer outside it would leave a known holder short.
func (s *Service) compare(ctx context.Context, rep *Report, at common.Hash, expected map[[2]string]int64, owners, invoices map[string]bool) error {
	var keys [][2]string
	var q []chain.Holding
	for _, a := range s.fx.Actors {
		if !owners[a.Alias] {
			continue
		}
		keys, q = append(keys, [2]string{a.Alias, cashAsset}), append(q, chain.Holding{Owner: a.Address()})
	}
	for inv := range invoices {
		n, err := fixtures.InvoiceNumber(inv)
		if err != nil {
			return err
		}
		for _, a := range s.fx.Actors {
			if owners[a.Alias] {
				keys = append(keys, [2]string{a.Alias, inv})
				q = append(q, chain.Holding{Owner: a.Address(), Invoice: big.NewInt(n)})
			}
		}
	}
	got, err := s.chain.Balances(ctx, at, q)
	if err != nil {
		return err
	}
	if len(got) != len(q) {
		return fmt.Errorf("asked for %d balances, got %d", len(q), len(got))
	}
	for i, k := range keys {
		want := big.NewInt(expected[k])
		diff := new(big.Int).Sub(got[i], want)
		if diff.Sign() != 0 {
			rep.Differences++
		}
		if k[1] == cashAsset || diff.Sign() != 0 || want.Sign() != 0 || got[i].Sign() != 0 {
			rep.Rows = append(rep.Rows, Position{k[0], k[1], want.String(), got[i].String(), diff.String()})
		}
	}
	return nil
}
