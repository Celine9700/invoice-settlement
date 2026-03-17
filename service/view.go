package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"settlement/chain"
	"settlement/fixtures"
)

type Move struct {
	Owner string `json:"owner"`
	Asset string `json:"asset"`
	Units int64  `json:"units,string"`
}

type decision struct {
	Role      string    `json:"role"`
	Actor     string    `json:"actor"`
	Decision  string    `json:"decision"`
	At        time.Time `json:"at"`
	signature []byte
}

type attemptView struct {
	Action string  `json:"action"`
	TxHash string  `json:"txHash"`
	Status string  `json:"status"`
	Height *uint64 `json:"height,omitempty"`
}

type HistoryView struct {
	State string    `json:"state"`
	Note  string    `json:"note"`
	At    time.Time `json:"at"`
}

// View is what GET /instructions/{id} returns.
type View struct {
	ID        string    `json:"id"`
	State     string    `json:"state"`
	Reason    string    `json:"reason,omitempty"`
	Requester string    `json:"requester"`
	Buyer     string    `json:"buyer"`
	Seller    string    `json:"seller"`
	Invoice   string    `json:"invoice"`
	CashCents int64     `json:"cashCents,string"`
	ExpiresAt time.Time `json:"expiresAt"`
	TermsHash string    `json:"termsHash"`
	Preview   struct {
		Summary          string   `json:"summary"`
		Moves            []Move   `json:"moves"`
		MissingApprovals []string `json:"missingApprovals"`
	} `json:"preview"`
	Decisions []decision    `json:"decisions"`
	Attempts  []attemptView `json:"attempts"`
	History   []HistoryView `json:"history"`
}

// moves returns four journal lines that balance separately for each asset.
func (i instruction) moves() []Move {
	return []Move{
		{i.Buyer, cashAsset, -i.Cents},
		{i.Seller, cashAsset, i.Cents},
		{i.Seller, i.Invoice, -1},
		{i.Buyer, i.Invoice, 1},
	}
}

func missingApprovals(have map[string]decision) []string {
	out := []string{}
	for _, role := range []string{"buyer", "seller", "approver"} {
		if have[role].Decision != "approve" {
			out = append(out, role)
		}
	}
	return out
}

func decisions(ctx context.Context, tx pgx.Tx, id string) (map[string]decision, error) {
	rows, err := tx.Query(ctx, `SELECT role, actor, decision, decided_at, signature FROM decisions WHERE instruction_id=$1`, id)
	if err != nil {
		return nil, err
	}
	out := map[string]decision{}
	var d decision
	_, err = pgx.ForEachRow(rows, []any{&d.Role, &d.Actor, &d.Decision, &d.At, &d.signature}, func() error {
		out[d.Role] = d
		return nil
	})
	return out, err
}

func (s *Service) view(ctx context.Context, id string, a fixtures.Actor) (*View, error) {
	var v View
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	err := pgx.BeginTxFunc(ctx, s.pool, opts, func(tx pgx.Tx) error {
		i, err := load(ctx, tx, id, false)
		if errors.Is(err, chain.ErrNotFound) || err == nil && !canSee(i, a) {
			return errHidden
		}
		if err != nil {
			return err
		}
		v = View{ID: i.ID, State: i.State, Reason: i.Reason, Requester: i.Requester, Buyer: i.Buyer, Seller: i.Seller,
			Invoice: i.Invoice, CashCents: i.Cents, ExpiresAt: i.ExpiresAt, TermsHash: i.TermsHash.Hex(),
			Decisions: []decision{}, Attempts: []attemptView{}}
		have, err := decisions(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, role := range []string{"buyer", "seller", "approver", "canceller"} {
			if d, ok := have[role]; ok {
				v.Decisions = append(v.Decisions, d)
			}
		}
		v.Preview.Summary = fmt.Sprintf("%s pays %s %d cents and receives %s", i.Buyer, i.Seller, i.Cents, i.Invoice)
		v.Preview.Moves = i.moves()
		v.Preview.MissingApprovals = missingApprovals(have)

		rows, err := tx.Query(ctx, `SELECT action, tx_hash, status, height FROM attempts WHERE instruction_id=$1 ORDER BY nonce`, id)
		if err != nil {
			return err
		}
		var at attemptView
		var h []byte
		if _, err = pgx.ForEachRow(rows, []any{&at.Action, &h, &at.Status, &at.Height}, func() error {
			at.TxHash = hexBytes(h)
			v.Attempts = append(v.Attempts, at)
			at.Height = nil
			return nil
		}); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT state, note, at FROM history WHERE instruction_id=$1 ORDER BY seq`, id)
		if err != nil {
			return err
		}
		v.History, err = pgx.CollectRows(rows, pgx.RowToStructByPos[HistoryView])
		return err
	})
	return &v, err
}
