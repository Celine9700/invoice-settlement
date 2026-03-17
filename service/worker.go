package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/big"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/jackc/pgx/v5"

	"settlement/chain"
)

// Run reads events and dispatches transactions in one loop. An advisory
// lock lets only one worker run against a shared database.
func (s *Service) Run(ctx context.Context, every time.Duration) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	for got := false; !got; {
		if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(3004)`).Scan(&got); err != nil {
			return err
		}
		if !got && !sleep(ctx, 50*time.Millisecond) {
			return nil
		}
	}
	defer conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(3004)`)
	if err := s.Recover(ctx); err != nil {
		return err
	}
	for {
		// The lock lives on this connection. Losing it ends the process.
		if err := conn.Ping(ctx); err != nil && ctx.Err() == nil {
			return fmt.Errorf("lost the worker lock: %w", err)
		}
		if err := s.Tick(ctx); err != nil && ctx.Err() == nil {
			log.Printf("worker: %v", err) // the next tick starts from committed state
		}
		if !sleep(ctx, every) {
			return nil
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// Recover checks every open attempt at startup. The last process may
// have crashed after saving a transaction but before getting a reply.
func (s *Service) Recover(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE attempts SET status='prepared' WHERE status='sent'`); err != nil {
			return err
		}
		return s.toChecking(ctx, tx, `SELECT i.id FROM instructions i JOIN attempts a ON a.instruction_id=i.id
			WHERE a.action='settle' AND a.status='prepared' AND i.state IN ('authorized','submitted')`,
			"service restarted; outcome of the submission is unknown")
	})
}

func (s *Service) toChecking(ctx context.Context, tx pgx.Tx, query, note string, args ...any) error {
	ids, err := collect[string](ctx, tx, query, args...)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := setState(ctx, tx, id, "checking", "", note); err != nil {
			return err
		}
	}
	return nil
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func collect[T any](ctx context.Context, q querier, sql string, args ...any) ([]T, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[T])
}

// Tick reads blocks, applies finality, posts entries, checks retries and sends new work.
// An unresolved exception stops the whole round before it starts.
func (s *Service) Tick(ctx context.Context) error {
	for _, step := range []func(context.Context) error{s.syncBlocks, s.accept, s.post, s.recheck, s.dispatch} {
		var paused bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM exceptions WHERE resolved_at IS NULL)`).Scan(&paused); err != nil {
			return err
		}
		if paused {
			return nil
		}
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

// raise records an exception and pauses the worker until someone resolves it.
// For now, set exceptions.resolved_at manually. Add an operator endpoint
// before handing this to a larger team.
func (s *Service) raise(ctx context.Context, kind, detail, id string) error {
	log.Printf("exception %s: %s", kind, detail)
	_, err := s.pool.Exec(ctx, `INSERT INTO exceptions (kind, detail, instruction_id) VALUES ($1,$2,nullif($3,''))`, kind, detail, id)
	return err
}

type storedBlock struct {
	Height uint64
	Hash   []byte
	Status string
}

func (s *Service) tip(ctx context.Context) (storedBlock, error) {
	b := storedBlock{Height: s.dep.Opening.Height, Hash: s.dep.Opening.Hash.Bytes(), Status: "accepted"}
	err := s.pool.QueryRow(ctx, `SELECT height, hash, status FROM blocks WHERE status <> 'superseded' ORDER BY height DESC LIMIT 1`).
		Scan(&b.Height, &b.Hash, &b.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return b, err
}

// syncBlocks follows the canonical chain from the last stored block.
// We keep events from replaced blocks and mark those blocks superseded.
func (s *Service) syncBlocks(ctx context.Context) error {
	var tip storedBlock
	for {
		var err error
		if tip, err = s.tip(ctx); err != nil {
			return err
		}
		b, err := s.chain.Block(ctx, tip.Height)
		if err != nil && !errors.Is(err, chain.ErrNotFound) {
			return err
		}
		if err == nil && b.Hash == common.BytesToHash(tip.Hash) {
			break
		}
		if tip.Status == "accepted" {
			return s.raise(ctx, "accepted_history_changed", fmt.Sprintf(
				"accepted block %d %s is no longer canonical", tip.Height, hexBytes(tip.Hash)), "")
		}
		if err := s.supersede(ctx, tip); err != nil {
			return err
		}
	}
	parent := common.BytesToHash(tip.Hash)
	for next := tip.Height + 1; ; {
		var blocks []chain.Block
		for len(blocks) < s.batch {
			b, err := s.chain.Block(ctx, next)
			if errors.Is(err, chain.ErrNotFound) {
				break
			}
			if err != nil {
				return err
			}
			if b.Parent != parent {
				break // chain changed mid-read, retry on the next tick
			}
			blocks, parent, next = append(blocks, b), b.Hash, next+1
		}
		if len(blocks) == 0 {
			return nil
		}
		if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			for _, b := range blocks {
				if err := s.insertBlock(ctx, tx, b); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
}

func (s *Service) supersede(ctx context.Context, b storedBlock) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE blocks SET status='superseded', superseded_at=now() WHERE network=$1 AND hash=$2`, s.dep.Network, b.Hash); err != nil {
			return err
		}
		if err := s.toChecking(ctx, tx, `SELECT i.id FROM instructions i JOIN attempts a ON a.instruction_id=i.id
			WHERE a.action='settle' AND a.block_hash=$1 AND i.state='included'`,
			fmt.Sprintf("block %d %s was replaced before acceptance", b.Height, hexBytes(b.Hash)), b.Hash); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE attempts SET status='prepared', ok=NULL, block_hash=NULL, height=NULL
			WHERE block_hash=$1 AND status='included'`, b.Hash)
		return err
	})
}

func (s *Service) insertBlock(ctx context.Context, tx pgx.Tx, b chain.Block) error {
	// A superseded block can become canonical again.
	if _, err := tx.Exec(ctx, `INSERT INTO blocks (network, hash, height, parent, time) VALUES ($1,$2,$3,$4,$5)
		ON CONFLICT (network, hash) DO UPDATE SET status='pending'`,
		s.dep.Network, b.Hash.Bytes(), b.Height, b.Parent.Bytes(), time.Unix(int64(b.Time), 0)); err != nil {
		return err
	}
	for _, e := range b.Events {
		if err := s.insertEvent(ctx, tx, b, e); err != nil {
			return err
		}
	}
	for _, r := range b.Receipts {
		var id, action string
		err := tx.QueryRow(ctx, `UPDATE attempts SET status='included', ok=$2, block_hash=$3, height=$4 WHERE tx_hash=$1
			AND status IN ('prepared','sent') RETURNING instruction_id, action`, r.TxHash.Bytes(), r.OK, b.Hash.Bytes(), b.Height).Scan(&id, &action)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if action == "settle" {
			note := fmt.Sprintf("found in pending block %d %s", b.Height, b.Hash)
			if !r.OK {
				note = fmt.Sprintf("reverted in pending block %d %s", b.Height, b.Hash)
			}
			if err := setState(ctx, tx, id, "included", "", note); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) insertEvent(ctx context.Context, tx pgx.Tx, b chain.Block, e chain.Event) error {
	var buyer, seller []byte
	var invoice, cents any
	if e.Kind == "settled" {
		buyer, seller = e.Buyer.Bytes(), e.Seller.Bytes()
		invoice, cents = e.InvoiceID.String(), e.CashCents.String()
	}
	// The key makes a repeated delivery of the same log a no-op.
	_, err := tx.Exec(ctx, `INSERT INTO events (network, block_hash, tx_hash, log_index, kind, settlement_id, terms_hash, buyer, seller, invoice_id, cash_cents)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::text::numeric,$11::text::numeric) ON CONFLICT DO NOTHING`,
		s.dep.Network, b.Hash.Bytes(), e.TxHash.Bytes(), int64(e.LogIndex), e.Kind, strings.ToValidUTF8(e.SettlementID, "?"),
		e.TermsHash.Bytes(), buyer, seller, invoice, cents)
	return err
}

// accept applies the fixture's finality signal to stored blocks.
func (s *Service) accept(ctx context.Context) error {
	ref, err := s.chain.Accepted(ctx)
	if err != nil {
		return err
	}
	var have storedBlock
	err = s.pool.QueryRow(ctx, `SELECT height, hash, status FROM blocks WHERE status='accepted' ORDER BY height DESC LIMIT 1`).
		Scan(&have.Height, &have.Hash, &have.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		have = storedBlock{Height: s.dep.Opening.Height, Hash: s.dep.Opening.Hash.Bytes()}
	} else if err != nil {
		return err
	}
	if ref.Height < have.Height || ref.Height == have.Height && ref.Hash != common.BytesToHash(have.Hash) {
		return s.raise(ctx, "accepted_history_changed", fmt.Sprintf("accepted block moved from %d %s to %d %s",
			have.Height, hexBytes(have.Hash), ref.Height, ref.Hash), "")
	}
	if ref.Height == have.Height {
		return nil
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var stored bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM blocks WHERE network=$1 AND hash=$2 AND status='pending')`,
			s.dep.Network, ref.Hash.Bytes()).Scan(&stored); err != nil {
			return err
		}
		if !stored {
			return nil // check again next tick in case the block is missing or was replaced
		}
		_, err := tx.Exec(ctx, `UPDATE blocks SET status='accepted' WHERE network=$1 AND status='pending' AND height<=$2`, s.dep.Network, ref.Height)
		return err
	})
}

type evidence struct {
	block, tx     []byte
	logIndex      int64
	id            string
	height        uint64
	termsHash     []byte
	buyer, seller []byte
	invoice       string
	cents         string
}

// post records accepted settlements in the journal. It closes attempts
// that ended in a revert or cancellation without posting entries.
func (s *Service) post(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `SELECT e.block_hash, e.tx_hash, e.log_index, e.settlement_id, b.height, e.terms_hash,
			e.buyer, e.seller, e.invoice_id::text, e.cash_cents::text
		FROM events e JOIN blocks b USING (network)
		LEFT JOIN journal_entries j USING (network, block_hash, tx_hash, log_index)
		WHERE b.hash = e.block_hash AND b.status='accepted' AND e.kind='settled' AND j.settlement_id IS NULL
		ORDER BY b.height, e.log_index`)
	if err != nil {
		return err
	}
	todo, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (e evidence, err error) {
		err = r.Scan(&e.block, &e.tx, &e.logIndex, &e.id, &e.height, &e.termsHash, &e.buyer, &e.seller, &e.invoice, &e.cents)
		return e, err
	})
	if err != nil {
		return err
	}
	for _, e := range todo {
		var conflict string
		err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) (err error) {
			conflict, err = s.postOne(ctx, tx, e)
			return err
		})
		if err != nil {
			return fmt.Errorf("posting %s: %w", e.id, err)
		}
		if conflict != "" {
			return s.raise(ctx, "conflicting_evidence", fmt.Sprintf("%s: %s (tx %s in block %d)", e.id, conflict, hexBytes(e.tx), e.height), e.id)
		}
	}
	return s.close(ctx)
}

// postOne saves the entry, its four lines and the settled state together.
// If the evidence disagrees with the instruction, it explains why and
// leaves the journal untouched.
func (s *Service) postOne(ctx context.Context, tx pgx.Tx, e evidence) (conflict string, err error) {
	i, err := load(ctx, tx, e.id, true)
	if errors.Is(err, chain.ErrNotFound) {
		return "accepted settlement has no instruction", nil
	}
	if err != nil {
		return "", err
	}
	if common.BytesToHash(e.termsHash) != i.TermsHash || s.byAddr[common.BytesToAddress(e.buyer)] != i.Buyer ||
		s.byAddr[common.BytesToAddress(e.seller)] != i.Seller || e.invoice != fmt.Sprint(i.InvoiceNo) || e.cents != fmt.Sprint(i.Cents) {
		return "accepted event does not match the agreed terms", nil
	}
	if i.State == "cancelled" || i.State == "failed" {
		return "accepted settlement of an instruction that is " + i.State, nil
	}
	tag, err := tx.Exec(ctx, `INSERT INTO journal_entries (settlement_id, network, block_hash, tx_hash, log_index, height)
		VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, e.id, s.dep.Network, e.block, e.tx, e.logIndex, e.height)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return "a second accepted event claims an id that is already posted", nil
	}
	batch := &pgx.Batch{}
	for n, m := range i.moves() {
		batch.Queue(`INSERT INTO journal_lines (settlement_id, line_no, owner, asset, units) VALUES ($1,$2,$3,$4,$5)`, e.id, n+1, m.Owner, m.Asset, m.Units)
	}
	batch.Queue(`UPDATE attempts SET status='final' WHERE instruction_id=$1 AND action='settle'`, e.id)
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return "", err
	}
	if err := setState(ctx, tx, e.id, "settled", "", fmt.Sprintf("posted from accepted block %d", e.height)); err != nil {
		return "", err
	}
	s.failpoint("before_journal_commit")
	return "", nil
}

// close finishes accepted attempts that produce no journal entry.
func (s *Service) close(ctx context.Context) error {
	type row struct {
		ID, Action string
		OK         bool
		Height     uint64
		Raw        []byte
	}
	rows, err := s.pool.Query(ctx, `SELECT a.instruction_id, a.action, a.ok, a.height, a.raw FROM attempts a
		JOIN blocks b ON b.network=$1 AND b.hash=a.block_hash
		WHERE a.status='included' AND b.status='accepted' ORDER BY a.nonce`, s.dep.Network)
	if err != nil {
		return err
	}
	done, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		return err
	}
	for _, r := range done {
		switch {
		case r.Action == "settle" && r.OK:
			return s.raise(ctx, "conflicting_evidence", r.ID+": accepted success without a settlement event", r.ID)
		case r.Action == "cancel" && !r.OK:
			return s.raise(ctx, "cancellation_reverted", r.ID+": the contract refused the cancellation", r.ID)
		}
		status, reason := "final", ""
		if !r.OK {
			status = "reverted"
			if reason, err = s.revertReason(ctx, r.Raw, r.Height); err != nil {
				return err
			}
		}
		if err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE attempts SET status=$3 WHERE instruction_id=$1 AND action=$2`, r.ID, r.Action, status); err != nil {
				return err
			}
			if r.Action == "cancel" {
				return addHistory(ctx, tx, r.ID, "cancelled", fmt.Sprintf("contract recorded the cancellation in accepted block %d", r.Height))
			}
			return setState(ctx, tx, r.ID, "failed", reason, fmt.Sprintf("reverted in accepted block %d: %s; no assets moved", r.Height, reason))
		}); err != nil {
			return err
		}
	}
	return nil
}

// revertReason replays the call on the state at the end of its block.
func (s *Service) revertReason(ctx context.Context, raw []byte, height uint64) (string, error) {
	var tx types.Transaction
	if err := tx.UnmarshalBinary(raw); err != nil {
		return "", err
	}
	reason, err := s.chain.DryRun(ctx, s.fx.Actor("D").Address(), tx.Data(), height)
	if reason == "" && err == nil {
		reason = "reverted on chain; not reproducible at the end of the block"
	}
	return reason, err
}

// recheck asks the node about pending submissions. If the node has no
// record of one, resend the original signed bytes.
func (s *Service) recheck(ctx context.Context) error {
	type row struct {
		ID, Action, State string
		Hash, Raw         []byte
	}
	rows, err := s.pool.Query(ctx, `SELECT a.instruction_id, a.action, i.state, a.tx_hash, a.raw FROM attempts a JOIN instructions i ON i.id=a.instruction_id
		WHERE a.status='prepared' OR a.status='sent' AND a.checked_at < clock_timestamp() - $1::interval ORDER BY a.nonce`, s.Recheck)
	if err != nil {
		return err
	}
	open, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		return err
	}
	for _, r := range open {
		note := "node already has the original transaction"
		known, err := s.chain.Known(ctx, common.BytesToHash(r.Hash))
		if err != nil {
			return err
		}
		if !known {
			note = "node does not have it; sent the same signed transaction again"
			if err := s.chain.Send(ctx, r.Raw); err != nil {
				return fmt.Errorf("resending %s: %w", r.ID, err)
			}
		}
		if err := s.markSent(ctx, r.ID, r.Action, r.State, note); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) markSent(ctx context.Context, id, action, state, note string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// No need to wait for a disk flush here. If we lose this update,
		// recovery checks the prepared transaction by its hash.
		if _, err := tx.Exec(ctx, `SET LOCAL synchronous_commit = off`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE attempts SET status='sent', checked_at=clock_timestamp() WHERE instruction_id=$1 AND action=$2`, id, action); err != nil {
			return err
		}
		if action != "settle" || state == "submitted" {
			return nil
		}
		return setState(ctx, tx, id, "submitted", "", note)
	})
}

// dispatch sends a small batch of released instructions with no prior
// attempt so journal entries don't wait behind the entire queue.
func (s *Service) dispatch(ctx context.Context) error {
	ids, err := collect[string](ctx, s.pool, `SELECT o.instruction_id FROM outbox o WHERE o.released
		AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.instruction_id=o.instruction_id AND a.action=o.action)
		AND NOT EXISTS (SELECT 1 FROM instructions i WHERE i.id=o.instruction_id AND i.state='failed')
		ORDER BY o.instruction_id LIMIT 20`)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.dispatchOne(ctx, id); err != nil {
			return fmt.Errorf("dispatching %s: %w", id, err)
		}
	}
	return nil
}

func (s *Service) dispatchOne(ctx context.Context, id string) error {
	from := s.fx.Actor("D")
	firstNonce, err := s.chain.Nonce(ctx, from.Address())
	if err != nil {
		return err
	}
	var action, refused string
	var raw []byte
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		i, err := load(ctx, tx, id, true)
		if err != nil {
			return err
		}
		var data []byte
		if action, data, err = s.callData(ctx, tx, i); err != nil {
			return err
		}
		if action == "settle" {
			// Skip the gas bill if the transaction would already revert.
			// The contract still checks the terms at execution time.
			if refused, err = s.chain.DryRun(ctx, from.Address(), data, 0); err != nil {
				return err
			}
			if refused != "" {
				return setState(ctx, tx, id, "failed", refused, "not sent, the contract would refuse it: "+refused)
			}
		}
		var nonce int64
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(nonce)+1, $1) FROM attempts`, int64(firstNonce)).Scan(&nonce); err != nil {
			return err
		}
		signed, err := types.SignNewTx(from.Key(), types.LatestSignerForChainID(s.domain.ChainID), &types.DynamicFeeTx{
			ChainID: s.domain.ChainID, Nonce: uint64(nonce), To: &s.dep.Contracts.Settlement, Data: data,
			// Fixed gas and fees work on the local chain. On a public chain,
			// estimate fees and reuse the nonce when raising a pending fee.
			Gas: 400_000, GasTipCap: big.NewInt(1e9), GasFeeCap: big.NewInt(500e9)})
		if err != nil {
			return err
		}
		if raw, err = signed.MarshalBinary(); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO attempts (instruction_id, action, nonce, tx_hash, raw) VALUES ($1,$2,$3,$4,$5)`,
			id, action, nonce, signed.Hash().Bytes(), raw)
		return err
	})
	if err != nil || refused != "" {
		return err
	}
	s.failpoint("before_broadcast")
	if err := s.chain.Send(ctx, raw); err != nil {
		// The node may have received it. Leave the attempt prepared for recheck.
		return errors.Join(err, pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			return s.toChecking(ctx, tx, `SELECT id FROM instructions WHERE id=$1 AND state='authorized'`, "no answer to the submission", id)
		}))
	}
	s.failpoint("after_broadcast")
	return s.markSent(ctx, id, action, "authorized", "submitted once")
}

func (s *Service) callData(ctx context.Context, tx pgx.Tx, i instruction) (action string, data []byte, err error) {
	if err := tx.QueryRow(ctx, `SELECT action FROM outbox WHERE instruction_id=$1 AND released`, i.ID).Scan(&action); err != nil {
		return "", nil, err
	}
	have, err := decisions(ctx, tx, i.ID)
	if err != nil {
		return "", nil, err
	}
	t, err := s.onChain(i.ID, i.Requester, i.terms)
	if err != nil {
		return "", nil, err
	}
	if s.domain.TermsHash(t) != i.TermsHash {
		return "", nil, errors.New("stored terms do not match the signed hash")
	}
	if action == "settle" {
		data, err = chain.SettleCall(t, have["buyer"].signature, have["seller"].signature, have["approver"].signature)
		return action, data, err
	}
	for _, d := range have {
		if d.Decision == "reject" {
			data, err = chain.CancelCall(t, d.signature)
			return action, data, err
		}
	}
	return "", nil, errors.New("cancellation has no signature")
}
