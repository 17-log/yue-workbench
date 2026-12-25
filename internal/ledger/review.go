package ledger

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

const ReviewSchema = `
CREATE TABLE usage_manual_resolutions(
	request_id TEXT PRIMARY KEY REFERENCES usage_requests(id), actor TEXT NOT NULL,
	charge INTEGER NOT NULL CHECK(charge>=0), evidence_sha256 TEXT NOT NULL, reason TEXT NOT NULL, created INTEGER NOT NULL
);
CREATE TABLE usage_late_observations(
	request_id TEXT PRIMARY KEY REFERENCES usage_manual_resolutions(request_id),
	input_tokens INTEGER NOT NULL, cached_tokens INTEGER NOT NULL, output_tokens INTEGER NOT NULL, reasoning_tokens INTEGER NOT NULL,
	calculated INTEGER NOT NULL, created INTEGER NOT NULL
);
CREATE INDEX usage_review_queue ON usage_requests(tenant,state,created,id);
CREATE INDEX usage_outbox_review ON usage_settlement_outbox(state,created,request_id);
CREATE TABLE route_reviews(
	id TEXT PRIMARY KEY, route TEXT NOT NULL, trigger TEXT NOT NULL, actor TEXT NOT NULL, price_id TEXT NOT NULL,
	adapter TEXT NOT NULL, route_sha256 TEXT NOT NULL, input_limit INTEGER NOT NULL, output_limit INTEGER NOT NULL, count_input INTEGER NOT NULL,
	evidence_sha256 TEXT NOT NULL, reason TEXT NOT NULL, created INTEGER NOT NULL
);
CREATE TABLE route_pause_events(
	id TEXT PRIMARY KEY, route TEXT NOT NULL, request_id TEXT NOT NULL REFERENCES usage_requests(id),
	reason TEXT NOT NULL, created INTEGER NOT NULL, review TEXT REFERENCES route_reviews(id), UNIQUE(request_id,reason)
);
CREATE INDEX route_open_pauses ON route_pause_events(route,review,created);
ALTER TABLE route_pauses ADD COLUMN event_id TEXT NOT NULL DEFAULT '';
INSERT INTO route_pause_events(id,route,request_id,reason,created)
	SELECT u.id,p.route,u.id,'legacy_pause',u.created FROM route_pauses p JOIN usage_requests u ON u.id=p.request;
UPDATE route_pauses SET event_id=request;
`

var ErrUnresolvedRoute = errors.New("ROUTE_REVIEW_PENDING")

type ManualResolution struct {
	Actor, Evidence, Reason string
	Charge                  int64
}

// ResolveUnknownInTx is called with the tenant lock and records a reviewed
// customer charge at the original admission period, without fabricating usage.
func (l Ledger) ResolveUnknownInTx(ctx context.Context, tx *sql.Tx, tenant, id string, decision ManualResolution, at time.Time) error {
	r := Request{ID: id, Tenant: tenant}
	err := tx.QueryRowContext(ctx, l.Dialect.ForUpdate(`SELECT member,month,reserved,state
		FROM usage_requests WHERE tenant=$1 AND id=$2`), tenant, id).Scan(&r.Member, &r.Month, &r.Reserved, &r.State)
	if err != nil {
		return err
	}
	if r.State != "reconciliation_required" {
		return ErrConflict
	}
	if decision.Charge < 0 || decision.Charge > r.Reserved {
		return ErrUsage
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO usage_manual_resolutions(request_id,actor,charge,evidence_sha256,reason,created)
		VALUES($1,$2,$3,$4,$5,$6)`, id, decision.Actor, decision.Charge, decision.Evidence, decision.Reason, at.Unix()); err != nil {
		return err
	}
	return commitOutcome(ctx, tx, r, "settled", decision.Charge, sql.NullInt64{}, nil, at)
}

func (l Ledger) observeReviewedUsage(ctx context.Context, tx *sql.Tx, r Request, observed Usage, now time.Time) error {
	var previous Usage
	err := tx.QueryRowContext(ctx, `SELECT input_tokens,cached_tokens,output_tokens,reasoning_tokens FROM usage_late_observations WHERE request_id=$1`, r.ID).
		Scan(&previous.Input, &previous.Cached, &previous.Output, &previous.Reasoning)
	if err == nil {
		if previous != observed {
			return ErrUsageConflict
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	calculated, err := l.certifiedCharge(ctx, tx, r, observed, now)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO usage_late_observations(request_id,input_tokens,cached_tokens,output_tokens,reasoning_tokens,calculated,created)
		VALUES($1,$2,$3,$4,$5,$6,$7)`, r.ID, observed.Input, observed.Cached, observed.Output, observed.Reasoning, calculated, now.Unix())
	return err
}

func (l Ledger) pauseRouteInTx(ctx context.Context, tx *sql.Tx, tenant, route, request, reason string, now time.Time) error {
	if err := l.Dialect.Lock(ctx, tx, "billing-route", route); err != nil {
		return err
	}
	id := uuid.NewString()
	event, err := tx.ExecContext(ctx, `INSERT INTO route_pause_events(id,route,request_id,reason,created)
		VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, id, route, request, reason, now.Unix())
	if err != nil {
		return err
	}
	n, err := event.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO route_pauses(tenant,route,request,event_id) VALUES($1,$2,$3,$4)
		ON CONFLICT(tenant,route) DO UPDATE SET request=excluded.request,event_id=excluded.event_id`, tenant, route, request, id)
	return err
}

type RouteReview struct {
	Tenant                                                               string
	Route, Trigger, Actor, Price, Adapter, RouteDigest, Evidence, Reason string
	InputLimit, OutputLimit                                              int64
	CountInput                                                           bool
}

// ReviewRouteInTx expects the caller to hold the route lock across its checks
// of effective price and configuration as well as the review itself.
func (l Ledger) ReviewRouteInTx(ctx context.Context, tx *sql.Tx, review RouteReview, now time.Time) error {
	var pausedTenant, trigger string
	err := tx.QueryRowContext(ctx, `SELECT tenant,event_id FROM route_pauses
		WHERE route=$1 AND ($2='' OR tenant IN ($2,''))
		ORDER BY CASE WHEN tenant=$2 THEN 0 ELSE 1 END, tenant LIMIT 1`, review.Route, review.Tenant).Scan(&pausedTenant, &trigger)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && trigger != review.Trigger) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	var pending bool
	err = tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM route_pause_events e JOIN usage_requests u ON u.id=e.request_id
		WHERE e.route=$1 AND e.id=$2 AND e.review IS NULL AND ($3='' OR u.tenant=$3))
		OR EXISTS(SELECT 1 FROM route_pause_events e
		JOIN usage_requests u ON u.id=e.request_id LEFT JOIN ledger_incidents i ON i.tenant=u.tenant
		WHERE e.route=$1 AND e.review IS NULL AND ($3='' OR u.tenant=$3)
		AND (u.state NOT IN ('settled','released') OR i.tenant IS NOT NULL))`, review.Route, trigger, pausedTenant).Scan(&pending)
	if err != nil {
		return err
	}
	if pending {
		return ErrUnresolvedRoute
	}
	id := uuid.NewString()
	countInput := 0
	if review.CountInput {
		countInput = 1
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO route_reviews(id,route,trigger,actor,price_id,adapter,route_sha256,input_limit,output_limit,count_input,evidence_sha256,reason,created)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, id, review.Route, review.Trigger, review.Actor, review.Price,
		review.Adapter, review.RouteDigest, review.InputLimit, review.OutputLimit, countInput, review.Evidence, review.Reason, now.UnixMicro()); err != nil {
		return err
	}
	// A global pause and a tenant pause may coexist. Leave other active
	// triggers open so they can still be reviewed independently.
	if _, err = tx.ExecContext(ctx, `UPDATE route_pause_events SET review=$1 WHERE route=$2 AND review IS NULL
		AND NOT EXISTS (SELECT 1 FROM route_pauses p WHERE p.route=$2 AND p.tenant<>$3 AND p.event_id=route_pause_events.id)
		AND ($3='' OR EXISTS (SELECT 1 FROM usage_requests u WHERE u.id=route_pause_events.request_id AND u.tenant=$3))`, id, review.Route, pausedTenant); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "DELETE FROM route_pauses WHERE tenant=$1 AND route=$2 AND event_id=$3", pausedTenant, review.Route, review.Trigger)
	return err
}

type ReviewAges struct {
	Warning, Escalated int64
}

// ReviewBacklog reports outstanding work by the time it entered reconciliation.
func (l Ledger) ReviewBacklog(ctx context.Context, now time.Time) (ReviewAges, error) {
	var v ReviewAges
	err := l.DB.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN o.created>$2 THEN 1 END),COUNT(CASE WHEN o.created<=$2 THEN 1 END)
		FROM usage_settlement_outbox o JOIN usage_requests u ON u.id=o.request_id
		WHERE o.state='reconciliation_required' AND o.created<=$1 AND u.state='reconciliation_required'`,
		now.Add(-10*time.Minute).Unix(), now.Add(-24*time.Hour).Unix()).Scan(&v.Warning, &v.Escalated)
	return v, err
}
