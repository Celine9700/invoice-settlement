package service_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"settlement/harness"
	"settlement/reference"
	"settlement/service"
)

func TestP3_03_TenSimultaneousRetriesReturnOneID(t *testing.T) {
	t.Parallel()
	eq(t, "distinct ids", len(tenRetries(t, newScripted(t).Lab)), 1)
}

func TestP3_03_IdempotencyKeys(t *testing.T) {
	t.Parallel()
	x := newScripted(t)
	post := func(who, key string, edit func(*harness.Draft)) (int, harness.Answer) {
		t.Helper()
		d := harness.SET042()
		edit(&d)
		var a harness.Answer
		code, err := x.Call(ctx, who, "POST", "/instructions", key, d, &a)
		ok(t, err)
		return code, a
	}
	same := func(*harness.Draft) {}
	code, a := post("R", "demo-42", same)
	eq(t, "first", code, created)
	eq(t, "id", a.ID, "SET-042")
	code, _ = post("R", "demo-42", func(d *harness.Draft) { d.CashCents = "100001" })
	eq(t, "changed price", code, conflict)
	code, _ = post("R", "demo-42", func(d *harness.Draft) { d.ExpiresAt = "2030-01-01T12:00:01Z" })
	eq(t, "changed expiry", code, conflict)
	code, b := post("R", "demo-42", func(d *harness.Draft) { d.ExpiresAt = "2030-01-01T13:00:00+01:00" })
	eq(t, "same instant, other zone", code, okStatus)
	eq(t, "same id", b.ID, a.ID)
	code, _ = post("Q", "demo-42", same)
	eq(t, "same institution, other requester", code, conflict)
	code, c := post("R", "demo-43", same)
	eq(t, "new key", code, created)
	eq(t, "next id", c.ID, "SET-043")
	eq(t, "instructions", count(t, x.Lab, "instructions"), 2)
	eq(t, "blocked outbox rows", count(t, x.Lab, "outbox WHERE NOT released"), 2)
	// A late retry should still return the original instruction.
	x.Fix.Blocks[0].Time += 7200
	code, d := post("R", "demo-42", same)
	eq(t, "retry after expiry", code, okStatus)
	eq(t, "id after expiry", d.ID, "SET-042")
	code, e := post("R", "demo-44", same)
	eq(t, "new request after expiry", code, 422)
	eq(t, "code", e.Error.Code, "bad_terms")
	code, f, err := x.Decide(ctx, "B", "SET-042", "consents", "approve")
	ok(t, err)
	eq(t, "consent after expiry", code, conflict)
	eq(t, "code", f.Error.Code, "expired")
	v, err := x.AwaitState(ctx, "SET-042", "failed")
	ok(t, err)
	eq(t, "reason", v.Reason, "Expired")
}

func TestP3_03_RejectsBadInput(t *testing.T) {
	t.Parallel()
	x := newScripted(t)
	body := func(k, v string) string {
		m := map[string]string{"invoice": `"INV-07"`, "buyer": `"B"`, "seller": `"S"`, "cashCents": `"100000"`, "expiresAt": `"2030-01-01T12:00:00Z"`}
		m[k] = v
		var parts []string
		for k, v := range m {
			parts = append(parts, fmt.Sprintf("%q:%s", k, v))
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	for _, c := range []struct {
		field, value string
		status       int
	}{
		{"cashCents", `"1000.5"`, 422}, {"cashCents", `"-1"`, 422}, {"cashCents", `"+1"`, 422}, {"cashCents", `"0"`, 422}, {"cashCents", `"007"`, 422},
		{"cashCents", `"1e5"`, 422}, {"cashCents", `""`, 422}, {"cashCents", `" 1"`, 422}, {"cashCents", `"١"`, 422},
		{"cashCents", `"9223372036854775808"`, 422}, {"cashCents", `100000`, 400}, {"cashCents", `null`, 422},
		{"invoice", `"INV-007"`, 422}, {"invoice", `"INV-08"`, 422}, {"invoice", `"INV-7"`, 422}, {"invoice", `"'; DROP TABLE instructions; --"`, 422},
		{"buyer", `"S"`, 422}, {"seller", `"B"`, 422}, {"buyer", `"R"`, 422}, {"buyer", `"nobody"`, 422},
		{"expiresAt", `"2030-01-01T11:00:00Z"`, 422}, {"expiresAt", `"2030-01-01T12:00:00.5Z"`, 422}, {"expiresAt", `"tomorrow"`, 422},
		{"extra", `1`, 400},
	} {
		code, err := x.Call(ctx, "R", "POST", "/instructions", "k", body(c.field, c.value), nil)
		ok(t, err)
		eq(t, c.field+"="+c.value, code, c.status)
	}
	for name, raw := range map[string]string{"trailing data": body("buyer", `"B"`) + "{}", "not json": "x", "too large": `{"invoice":"` + strings.Repeat("x", 5000) + `"}`} {
		code, err := x.Call(ctx, "R", "POST", "/instructions", "k", raw, nil)
		ok(t, err)
		eq(t, name, code, 400)
	}
	code, err := x.Call(ctx, "R", "POST", "/instructions", "", harness.SET042(), nil)
	ok(t, err)
	eq(t, "no key", code, 400)
	eq(t, "rows", count(t, x.Lab, "instructions"), 0)
	// Even the largest valid amount must survive the round trip exactly.
	var a harness.Answer
	code, err = x.Call(ctx, "R", "POST", "/instructions", "max", body("cashCents", `"9223372036854775807"`), &a)
	ok(t, err)
	eq(t, "largest", code, created)
	eq(t, "largest amount", a.CashCents, 9223372036854775807)
}

func TestP3_03_ApprovalRolesRemainDistinct(t *testing.T) {
	t.Parallel()
	x := newScripted(t)
	var a harness.Answer
	_, err := x.Call(ctx, "R", "POST", "/instructions", "demo-42", harness.SET042(), &a)
	ok(t, err)
	if a.Preview.Summary != "B pays S 100000 cents and receives INV-07" || len(a.Preview.Moves) != 4 ||
		!slices.Equal(a.Preview.MissingApprovals, []string{"buyer", "seller", "approver"}) {
		t.Errorf("preview %+v", a.Preview)
	}
	call := func(who, method, path string, body any) (int, harness.Answer) {
		t.Helper()
		var r harness.Answer
		code, err := x.Call(ctx, who, method, path, "k", body, &r)
		ok(t, err)
		return code, r
	}
	path := "/instructions/" + a.ID
	yes := map[string]string{"decision": "approve", "termsHash": a.TermsHash}
	for _, c := range []struct {
		who, method, path string
		body              any
		want              int
	}{
		{"", "GET", path, nil, 401},
		{"D", "GET", path, nil, 401}, // an empty bearer token cannot authenticate
		{"C", "GET", path, nil, 404},
		{"C", "POST", path + "/consents", yes, 404},
		{"C", "POST", path + "/cancel", nil, 404},
		{"B", "POST", "/instructions", harness.SET042(), 403},
		{"R", "POST", path + "/consents", yes, 403},
		{"R", "POST", path + "/approval", yes, 403},
		{"B", "POST", path + "/approval", yes, 403},
		{"S", "POST", path + "/approval", yes, 403},
		{"O", "POST", path + "/consents", yes, 403},
		{"O", "POST", path + "/approval", yes, 409},
		{"B", "POST", path + "/consents", map[string]string{"decision": "approve", "termsHash": "0x00"}, 409},
		{"B", "POST", path + "/consents", map[string]string{"decision": "maybe", "termsHash": a.TermsHash}, 422},
		{"B", "POST", path + "/consents", yes, 200},
		{"B", "POST", path + "/consents", yes, 200}, // retry
		{"B", "POST", path + "/consents", map[string]string{"decision": "reject", "termsHash": a.TermsHash}, 409},
		{"S", "POST", path + "/consents", yes, 200},
		{"O", "POST", path + "/approval", yes, 200},
		{"O", "POST", path + "/approval", yes, 200}, // retry
		{"Q", "POST", path + "/approval", yes, 409}, // a second approver
		{"R", "GET", "/instructions/SET-999", nil, 404},
	} {
		code, r := call(c.who, c.method, c.path, c.body)
		if code != c.want {
			t.Errorf("%s %s %s = %d (%+v), want %d", c.who, c.method, c.path, code, r.Error, c.want)
		}
	}
	eq(t, "decisions", count(t, x.Lab, "decisions"), 3)
	eq(t, "released", count(t, x.Lab, "outbox WHERE released"), 1)
	for _, sql := range []string{ // the database refuses these on its own
		`INSERT INTO decisions VALUES ('SET-042','approver','R','approve',decode(repeat('00',65),'hex'))`,
		`INSERT INTO instructions (id,institution,idempotency_key,requester,buyer,seller,invoice,cash_cents,expires_at,terms_hash)
			VALUES ('X','N','k9','B','B','S','INV-07',1,now(),decode(repeat('00',32),'hex'))`,
		`UPDATE instructions SET cash_cents=1`,
		`UPDATE decisions SET actor='C'`,
		`DELETE FROM history`,
	} {
		if _, err := x.Pool.Exec(ctx, sql); err == nil {
			t.Errorf("database accepted %s", sql)
		}
	}
}

func TestP3_03_CancellationUntilDispatch(t *testing.T) {
	t.Parallel()
	l := newLab(t, 0, "")
	var a harness.Answer
	_, err := l.Call(ctx, "R", "POST", "/instructions", "k1", harness.SET042(), &a)
	ok(t, err)
	_, _, err = l.Decide(ctx, "B", a.ID, "consents", "approve")
	ok(t, err)
	code, v, err := l.Decide(ctx, "S", a.ID, "consents", "reject") // rejecting the terms cancels the instruction
	ok(t, err)
	eq(t, "reject", code, okStatus)
	eq(t, "state", v.State, "cancelled")
	ok(t, harness.Wait(10e9, func() (bool, error) { return count(t, l, "attempts WHERE status='sent' AND action='cancel'") == 1, nil }))
	h, err := l.MineAndAccept(ctx)
	ok(t, err)
	ok(t, harness.Wait(10e9, func() (bool, error) { return count(t, l, "attempts WHERE status='final'") == 1, nil }))
	eq(t, "cancelled events", count(t, l, "events WHERE kind='cancelled' AND settlement_id='SET-042'"), 1)
	rep, err := l.Report(ctx, "O", h)
	ok(t, err)
	eq(t, "balanced", rep.Balanced, true)
	code, _, err = l.Decide(ctx, "O", a.ID, "approval", "approve")
	ok(t, err)
	eq(t, "approve after cancel", code, conflict)

	id, err := l.Authorize(ctx, "k2", harness.SET042())
	ok(t, err)
	_, err = l.AwaitState(ctx, id, "submitted")
	ok(t, err)
	code, err = l.Call(ctx, "B", "POST", "/instructions/"+id+"/cancel", "", nil, nil)
	ok(t, err)
	eq(t, "cancel after dispatch", code, conflict)
}

func FuzzP3_03_CentsMatchReference(f *testing.F) {
	for _, s := range []string{"1", "0", "-1", "1.5", "9223372036854775807", "9223372036854775808", "99999999999999999999", "01", "", "1 ", "１"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		n, err := service.ParseCents(s)
		want, valid := reference.WholeCents(s)
		if (err == nil) != (valid && want.Sign() > 0) || err == nil && want.Int64() != n {
			t.Errorf("%q: service %d %v, reference %v %v", s, n, err, want, valid)
		}
	})
}
