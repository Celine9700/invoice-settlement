package service

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"

	"settlement/chain"
	"settlement/fixtures"
)

type apiError struct {
	Status  int      `json:"-"`
	Code    string   `json:"code"`
	Message string   `json:"message"`
	Missing []string `json:"missingApprovals,omitempty"`
}

func (e *apiError) Error() string { return e.Message }

func fail(status int, code, format string, a ...any) error {
	return &apiError{Status: status, Code: code, Message: fmt.Sprintf(format, a...)}
}

var errHidden = fail(http.StatusNotFound, "not_found", "no such instruction")

// Handler serves the API. Every route needs a bearer token.
// This fixture runs on loopback and has no rate limit. Add one
// before allowing connections from other hosts.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /instructions", s.route(s.create))
	mux.HandleFunc("GET /instructions/{id}", s.route(s.get))
	mux.HandleFunc("POST /instructions/{id}/consents", s.route(s.consent))
	mux.HandleFunc("POST /instructions/{id}/approval", s.route(s.approve))
	mux.HandleFunc("POST /instructions/{id}/cancel", s.route(s.cancel))
	mux.HandleFunc("GET /reconciliation", s.route(s.reconciliation))
	return mux
}

type handler func(r *http.Request, a fixtures.Actor) (int, any, error)

func (s *Service) route(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		a, ok := s.authenticate(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, &apiError{Status: http.StatusUnauthorized, Code: "unauthenticated", Message: "a valid bearer token is required"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		status, body, err := h(r, a)
		if err != nil {
			var ae *apiError
			if !errors.As(err, &ae) {
				log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
				ae = &apiError{Status: http.StatusInternalServerError, Code: "internal", Message: "internal error"}
			}
			writeError(w, ae)
			return
		}
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(body); err != nil {
			log.Printf("write response: %v", err)
		}
	}
}

func writeError(w http.ResponseWriter, e *apiError) {
	w.WriteHeader(e.Status)
	if err := json.NewEncoder(w).Encode(map[string]any{"error": e}); err != nil {
		log.Printf("write response: %v", err)
	}
}

// authenticate compares each token hash in constant time. It scans the
// whole list even after a match so it won't reveal the match position.
func (s *Service) authenticate(r *http.Request) (fixtures.Actor, bool) {
	var found fixtures.Actor
	ok := false
	token, isBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	got := sha256.Sum256([]byte(token))
	for _, a := range s.fx.Actors {
		want := sha256.Sum256([]byte(a.Token))
		if subtle.ConstantTimeCompare(got[:], want[:]) == 1 && a.Token != "" {
			found, ok = a, true
		}
	}
	return found, ok && isBearer
}

var keyRE = regexp.MustCompile(`^[\x21-\x7e]{1,128}$`)

func (s *Service) create(r *http.Request, a fixtures.Actor) (int, any, error) {
	ctx := r.Context()
	if !a.Is("requester") {
		return 0, nil, fail(http.StatusForbidden, "forbidden", "%s may not draft instructions", a.Alias)
	}
	key := r.Header.Get("Idempotency-Key")
	if !keyRE.MatchString(key) {
		return 0, nil, fail(http.StatusBadRequest, "bad_key", "Idempotency-Key must be 1 to 128 visible ASCII characters")
	}
	var req request
	if err := decodeStrict(r.Body, &req); err != nil {
		return 0, nil, fail(http.StatusBadRequest, "bad_json", "body: %v", err)
	}
	t, err := req.parse()
	if err != nil {
		return 0, nil, fail(http.StatusUnprocessableEntity, "bad_terms", "%v", err)
	}
	if !s.hasRole(t.Buyer, "buyer") || !s.hasRole(t.Seller, "seller") {
		return 0, nil, fail(http.StatusUnprocessableEntity, "bad_terms", "buyer or seller is not a known counterparty")
	}
	_, now, err := s.chain.Head(ctx)
	if err != nil {
		return 0, nil, err
	}
	status := http.StatusCreated
	var id string
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Requests with the same key wait here. Only one gets to insert.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, a.Institution+"\x1f"+key); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT id FROM instructions WHERE institution=$1 AND idempotency_key=$2`, a.Institution, key).Scan(&id)
		if err == nil {
			old, err := load(ctx, tx, id, false)
			if err != nil {
				return err
			}
			if old.Requester != a.Alias || old.terms != t {
				return fail(http.StatusConflict, "key_reused", "this Idempotency-Key was used for different terms")
			}
			status = http.StatusOK
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if uint64(t.ExpiresAt.Unix()) <= now {
			return fail(http.StatusUnprocessableEntity, "bad_terms", "expiresAt is not in the future")
		}
		var known bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM opening_positions WHERE asset=$1)`, t.Invoice).Scan(&known); err != nil {
			return err
		}
		if !known {
			return fail(http.StatusUnprocessableEntity, "bad_terms", "invoice %s is not in this ledger", t.Invoice)
		}
		return s.insertDraft(ctx, tx, &id, a, key, t)
	})
	if err != nil {
		return 0, nil, err
	}
	v, err := s.view(ctx, id, a)
	return status, v, err
}

func (s *Service) insertDraft(ctx context.Context, tx pgx.Tx, id *string, a fixtures.Actor, key string, t terms) error {
	var n int64
	if err := tx.QueryRow(ctx, `SELECT nextval('settlement_seq')`).Scan(&n); err != nil {
		return err
	}
	*id = fmt.Sprintf("SET-%03d", n)
	ct, err := s.onChain(*id, a.Alias, t)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO instructions
		(id, institution, idempotency_key, requester, buyer, seller, invoice, cash_cents, expires_at, terms_hash)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, *id, a.Institution, key, a.Alias, t.Buyer, t.Seller,
		t.Invoice, t.Cents, t.ExpiresAt, s.domain.TermsHash(ct).Bytes()); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO outbox (instruction_id) VALUES ($1)`, *id); err != nil {
		return err
	}
	return addHistory(ctx, tx, *id, "draft", "drafted by "+a.Alias+"; dispatch blocked until approved")
}

func (s *Service) hasRole(alias, role string) bool {
	return slices.ContainsFunc(s.fx.Actors, func(a fixtures.Actor) bool { return a.Alias == alias && a.Is(role) })
}

func canSee(i instruction, a fixtures.Actor) bool {
	return a.Is("approver") || slices.Contains([]string{i.Requester, i.Buyer, i.Seller}, a.Alias)
}

func (s *Service) get(r *http.Request, a fixtures.Actor) (int, any, error) {
	v, err := s.view(r.Context(), r.PathValue("id"), a)
	return http.StatusOK, v, err
}

func (s *Service) consent(r *http.Request, a fixtures.Actor) (int, any, error) {
	return s.decide(r, a, func(i instruction) (string, error) {
		switch a.Alias {
		case i.Buyer:
			return "buyer", nil
		case i.Seller:
			return "seller", nil
		}
		return "", fail(http.StatusForbidden, "forbidden", "only the buyer and the seller give consent")
	})
}

func (s *Service) approve(r *http.Request, a fixtures.Actor) (int, any, error) {
	return s.decide(r, a, func(i instruction) (string, error) {
		if !a.Is("approver") {
			return "", fail(http.StatusForbidden, "forbidden", "%s is not an approver", a.Alias)
		}
		if a.Alias == i.Requester || a.Alias == i.Buyer || a.Alias == i.Seller {
			return "", fail(http.StatusForbidden, "separation_of_duties", "%s is a party to this instruction and cannot approve it", a.Alias)
		}
		return "approver", nil
	})
}

// decide records a decision against the exact terms identified by the hash.
func (s *Service) decide(r *http.Request, a fixtures.Actor, roleOf func(instruction) (string, error)) (int, any, error) {
	ctx, id := r.Context(), r.PathValue("id")
	var body struct {
		Decision  string `json:"decision"`
		TermsHash string `json:"termsHash"`
	}
	if err := decodeStrict(r.Body, &body); err != nil {
		return 0, nil, fail(http.StatusBadRequest, "bad_json", "body: %v", err)
	}
	if body.Decision != "approve" && body.Decision != "reject" {
		return 0, nil, fail(http.StatusUnprocessableEntity, "bad_decision", "decision must be approve or reject")
	}
	_, now, err := s.chain.Head(ctx)
	if err != nil {
		return 0, nil, err
	}
	var refused error // report the error only after committing the expiry
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		i, err := load(ctx, tx, id, true)
		if errors.Is(err, chain.ErrNotFound) || err == nil && !canSee(i, a) {
			return errHidden
		}
		if err != nil {
			return err
		}
		role, err := roleOf(i)
		if err != nil {
			return err
		}
		if body.TermsHash != i.TermsHash.Hex() {
			return fail(http.StatusConflict, "terms_mismatch", "termsHash does not match the terms of %s", id)
		}
		prior, err := decisions(ctx, tx, id)
		if err != nil {
			return err
		}
		if p, ok := prior[role]; ok {
			if p.Actor == a.Alias && p.Decision == body.Decision {
				return nil // a retry sees the current state
			}
			return fail(http.StatusConflict, "already_decided", "the %s decision is already recorded", role)
		}
		if i.State != "draft" {
			return fail(http.StatusConflict, "wrong_state", "%s is %s", id, i.State)
		}
		if now >= uint64(i.ExpiresAt.Unix()) {
			refused = fail(http.StatusConflict, "expired", "%s expired at %s", id, i.ExpiresAt.Format(time.RFC3339))
			return setState(ctx, tx, id, "failed", "Expired", "expired before approval")
		}
		if body.Decision == "reject" {
			return s.withdraw(ctx, tx, i, role, a)
		}
		if missing := missingApprovals(prior); role == "approver" && len(missing) > 1 {
			e := &apiError{Status: http.StatusConflict, Code: "consent_missing",
				Message: "buyer and seller must consent first", Missing: missing[:len(missing)-1]}
			return e
		}
		sig, err := chain.Sign(i.TermsHash, a.Key())
		if err != nil {
			return err
		}
		if err := insertDecision(ctx, tx, id, role, a.Alias, body.Decision, sig); err != nil {
			return err
		}
		if role != "approver" {
			return addHistory(ctx, tx, id, "draft", role+" "+a.Alias+" consented")
		}
		if _, err := tx.Exec(ctx, `UPDATE outbox SET released=true WHERE instruction_id=$1`, id); err != nil {
			return err
		}
		return setState(ctx, tx, id, "authorized", "", "approved by "+a.Alias+"; dispatch released")
	})
	if err = errors.Join(err, refused); err != nil {
		return 0, nil, err
	}
	v, err := s.view(ctx, id, a)
	return http.StatusOK, v, err
}

func insertDecision(ctx context.Context, tx pgx.Tx, id, role, actor, decision string, sig []byte) error {
	_, err := tx.Exec(ctx, `INSERT INTO decisions (instruction_id, role, actor, decision, signature) VALUES ($1,$2,$3,$4,$5)`,
		id, role, actor, decision, sig)
	return err
}

// withdraw cancels locally and queues the same cancellation on chain.
func (s *Service) withdraw(ctx context.Context, tx pgx.Tx, i instruction, role string, a fixtures.Actor) error {
	sig, err := chain.Sign(s.domain.CancelHash(i.TermsHash), a.Key())
	if err != nil {
		return err
	}
	if err := insertDecision(ctx, tx, i.ID, role, a.Alias, "reject", sig); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE outbox SET action='cancel', released=true WHERE instruction_id=$1`, i.ID); err != nil {
		return err
	}
	return setState(ctx, tx, i.ID, "cancelled", "withdrawn by "+a.Alias, "withdrawn by "+a.Alias+"; cancellation queued for the contract")
}

func (s *Service) cancel(r *http.Request, a fixtures.Actor) (int, any, error) {
	ctx, id := r.Context(), r.PathValue("id")
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		i, err := load(ctx, tx, id, true)
		if errors.Is(err, chain.ErrNotFound) || err == nil && !canSee(i, a) {
			return errHidden
		}
		if err != nil {
			return err
		}
		prior, err := decisions(ctx, tx, id)
		if err != nil {
			return err
		}
		if prior["canceller"].Actor == a.Alias {
			return nil
		}
		// The dispatcher stores its attempt under the same row lock.
		var started bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM attempts WHERE instruction_id=$1)`, id).Scan(&started); err != nil {
			return err
		}
		if started || i.State != "draft" && i.State != "authorized" {
			return fail(http.StatusConflict, "too_late", "%s is %s and can no longer be cancelled", id, i.State)
		}
		return s.withdraw(ctx, tx, i, "canceller", a)
	})
	if err != nil {
		return 0, nil, err
	}
	v, err := s.view(ctx, id, a)
	return http.StatusOK, v, err
}

func (s *Service) reconciliation(r *http.Request, a fixtures.Actor) (int, any, error) {
	var height uint64
	if q := r.URL.Query().Get("height"); q != "" {
		n, err := strconv.ParseUint(q, 10, 63)
		if err != nil || n == 0 {
			return 0, nil, fail(http.StatusBadRequest, "bad_height", "height must be a positive whole number")
		}
		height = n
	}
	rep, err := s.Reconcile(r.Context(), height)
	if errors.Is(err, chain.ErrNotFound) {
		return 0, nil, fail(http.StatusConflict, "not_accepted", "that height is not an accepted block of this ledger")
	}
	if err != nil {
		return 0, nil, err
	}
	if !a.Is("approver") { // counterparties see their own positions only
		rep.Rows = slices.DeleteFunc(rep.Rows, func(x Position) bool { return x.Owner != a.Alias })
		rep.Unresolved = nil
	}
	return http.StatusOK, rep, nil
}

func hexBytes(b []byte) string { return common.BytesToHash(b).Hex() }
