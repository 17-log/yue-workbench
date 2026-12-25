package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"time"

	"github.com/17-log/yue-workbench/internal/database"
	"github.com/google/uuid"
)

var (
	ErrWallet        = errors.New("WALLET_INSUFFICIENT")
	ErrTenant        = errors.New("TENANT_BUDGET_EXCEEDED")
	ErrMember        = errors.New("MEMBER_BUDGET_EXCEEDED")
	ErrPaused        = errors.New("MODEL_ROUTE_PAUSED")
	ErrUsage         = errors.New("USAGE_INVALID")
	ErrUsageConflict = errors.New("USAGE_CONFLICT")
	ErrReplay        = errors.New("RESPONSE_NOT_REPLAYABLE")
	ErrInProgress    = errors.New("REQUEST_ALREADY_IN_PROGRESS")
	ErrConflict      = errors.New("IDEMPOTENCY_CONFLICT")
	decimal          = regexp.MustCompile(`^[0-9]{1,12}(\.[0-9]{1,12})?$`)
)

const Schema = financeSchema + `
CREATE TABLE IF NOT EXISTS wallets(tenant TEXT PRIMARY KEY, posted INTEGER NOT NULL DEFAULT 0 CHECK(posted>=0), reserved INTEGER NOT NULL DEFAULT 0 CHECK(reserved>=0 AND posted>=reserved), cap INTEGER CHECK(cap>=0), version INTEGER NOT NULL DEFAULT 1);
CREATE TABLE IF NOT EXISTS member_caps(tenant TEXT NOT NULL, member TEXT NOT NULL, cap INTEGER CHECK(cap>=0), version INTEGER NOT NULL DEFAULT 1, PRIMARY KEY(tenant,member));
CREATE TABLE IF NOT EXISTS periods(tenant TEXT NOT NULL, subject TEXT NOT NULL, month TEXT NOT NULL, spent INTEGER NOT NULL DEFAULT 0 CHECK(spent>=0), reserved INTEGER NOT NULL DEFAULT 0 CHECK(reserved>=0), PRIMARY KEY(tenant,subject,month));
CREATE TABLE IF NOT EXISTS usage_requests(id TEXT PRIMARY KEY, tenant TEXT NOT NULL, member TEXT NOT NULL, device TEXT NOT NULL, route TEXT NOT NULL, month TEXT NOT NULL, price_id TEXT NOT NULL, input_price TEXT NOT NULL, cached_price TEXT NOT NULL, output_price TEXT NOT NULL, reserved INTEGER NOT NULL CHECK(reserved>=0), amount INTEGER, calculated INTEGER, state TEXT NOT NULL, created INTEGER NOT NULL, idem TEXT, body_digest TEXT, UNIQUE(tenant,member,device,idem));
CREATE TABLE IF NOT EXISTS wallet_entries(tenant TEXT NOT NULL, source TEXT NOT NULL, kind TEXT NOT NULL, amount INTEGER NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(tenant,source));
CREATE TABLE IF NOT EXISTS route_pauses(route TEXT PRIMARY KEY, request TEXT NOT NULL);
`

const OutcomeSchema = `
ALTER TABLE usage_requests ADD COLUMN provider_attempt_id TEXT NOT NULL DEFAULT '';
UPDATE usage_requests SET provider_attempt_id=id WHERE provider_attempt_id='';
CREATE TABLE usage_settlement_outbox (
	request_id TEXT NOT NULL REFERENCES usage_requests(id),tenant TEXT NOT NULL,state TEXT NOT NULL,
	amount INTEGER,calculated INTEGER,created INTEGER NOT NULL,PRIMARY KEY(request_id,state)
);
`

const UsageBoundsSchema = `
ALTER TABLE usage_requests ADD COLUMN input_limit INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_requests ADD COLUMN output_limit INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_requests ADD COLUMN input_tokens INTEGER;
ALTER TABLE usage_requests ADD COLUMN cached_tokens INTEGER;
ALTER TABLE usage_requests ADD COLUMN output_tokens INTEGER;
ALTER TABLE usage_requests ADD COLUMN reasoning_tokens INTEGER;
`

const SampleUsageSchema = `
ALTER TABLE usage_requests ADD COLUMN sample_run TEXT NOT NULL DEFAULT '';
CREATE INDEX usage_sample_run ON usage_requests(tenant, device, sample_run) WHERE sample_run<>'';
`

const SampleSkillSchema = `
ALTER TABLE usage_requests ADD COLUMN sample_skill_version TEXT NOT NULL DEFAULT '';
`

const DesktopSampleEvidenceSchema = `
ALTER TABLE usage_requests ADD COLUMN desktop_sample INTEGER NOT NULL DEFAULT 0;
`

type Price struct{ ID, Input, Cached, Output, CacheCreation string }

type Usage struct {
	Input         int64
	Cached        int64
	CacheCreation int64
	Output        int64
	Reasoning     int64
}

func (u Usage) Valid() bool {
	return u.Input >= 0 && u.Cached >= 0 && u.CacheCreation >= 0 &&
		u.Cached+u.CacheCreation <= u.Input && u.Output >= 0 &&
		u.Reasoning >= 0 && u.Reasoning <= u.Output
}

// Charge uses exact decimal rates in CNY per million tokens, so each rate
// multiplied by its token count is already expressed in micro-CNY.
func (p Price) Charge(u Usage, ceiling bool) (int64, error) {
	if !u.Valid() {
		return 0, ErrUsage
	}
	cacheCreateRate := p.CacheCreation
	if cacheCreateRate == "" {
		cacheCreateRate = p.Input
	}
	sum := new(big.Rat)
	for _, line := range []struct {
		rate   string
		tokens int64
	}{
		{p.Input, u.Input - u.Cached - u.CacheCreation},
		{p.Cached, u.Cached},
		{cacheCreateRate, u.CacheCreation},
		{p.Output, u.Output},
	} {
		if !decimal.MatchString(line.rate) {
			return 0, fmt.Errorf("invalid price dimension")
		}
		rate, _ := new(big.Rat).SetString(line.rate)
		sum.Add(sum, rate.Mul(rate, new(big.Rat).SetInt64(line.tokens)))
	}
	if !ceiling {
		sum.Add(sum, big.NewRat(1, 2))
	}
	result, rem := new(big.Int), new(big.Int)
	result.QuoRem(sum.Num(), sum.Denom(), rem)
	if ceiling && rem.Sign() > 0 {
		result.Add(result, big.NewInt(1))
	}
	if !result.IsInt64() {
		return 0, fmt.Errorf("price overflow")
	}
	return result.Int64(), nil
}

type Ledger struct {
	DB              *sql.DB
	Dialect         database.Dialect
	CheckSettlement func(context.Context, *sql.Tx) error
}
type Request struct {
	SkillSlug, SkillVersion, SkillInvocationKey           string
	ID, Tenant, Member, Device, Route, Month, State       string
	Key, Digest, MemberName, DepartmentID, DepartmentName string
	Endpoint                                              string
	Stream                                                bool
	MeteringOnly                                          bool
	Price                                                 Price
	Reserved                                              int64
	InputLimit, OutputLimit                               int64
	Attempt                                               string
	SampleRun                                             string
	SampleSkill                                           string
	DesktopSample                                         bool
	DeploymentUseAt                                       int64
}
type Authorize func(*sql.Tx) error

func (l Ledger) Reserve(ctx context.Context, request Request, at time.Time, authorize Authorize) (Request, error) {
	return l.reserve(ctx, request, at, authorize, nil)
}

// ReserveForAdmission snapshots the current price and billing month under the
// tenant lock, using the time that will be recorded for the admission.
func (l Ledger) ReserveForAdmission(ctx context.Context, request Request, authorize Authorize, quote func(*sql.Tx, *Request, time.Time) error) (Request, error) {
	return l.reserve(ctx, request, time.Time{}, authorize, quote)
}

func (l Ledger) reserve(ctx context.Context, request Request, at time.Time, authorize Authorize, quote func(*sql.Tx, *Request, time.Time) error) (Request, error) {
	tx, err := l.DB.BeginTx(ctx, nil)
	if err != nil {
		return request, err
	}
	defer tx.Rollback()
	if err = l.Dialect.Lock(ctx, tx, "tenant", request.Tenant); err != nil {
		return request, err
	}
	if err = authorize(tx); err != nil {
		return request, err
	}
	if request.Key != "" {
		var digest, sampleRun, sampleSkill string
		var desktopSample bool
		err = tx.QueryRowContext(ctx, `SELECT id,state,body_digest,sample_run,sample_skill_version,desktop_sample FROM usage_requests WHERE tenant=$1 AND member=$2 AND device=$3 AND idem=$4`, request.Tenant, request.Member, request.Device, request.Key).Scan(&request.ID, &request.State, &digest, &sampleRun, &sampleSkill, &desktopSample)
		switch {
		case err == nil && (digest != request.Digest || sampleRun != request.SampleRun || sampleSkill != request.SampleSkill || desktopSample != request.DesktopSample):
			return request, ErrConflict
		case err == nil && (request.State == "reserved" || request.State == "dispatched"):
			return request, ErrInProgress
		case err == nil:
			return request, ErrReplay
		case !errors.Is(err, sql.ErrNoRows):
			return request, err
		}
	}
	var marker string
	err = tx.QueryRowContext(ctx, "SELECT tenant FROM ledger_incidents WHERE tenant=$1", request.Tenant).Scan(&marker)
	if err == nil {
		return request, ErrReconciliation
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return request, err
	}
	err = tx.QueryRowContext(ctx, "SELECT request FROM route_pauses WHERE route=$1 AND tenant IN ($2, '') LIMIT 1", request.Route, request.Tenant).Scan(&marker)
	if err == nil {
		return request, ErrPaused
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return request, err
	}

	if quote != nil {
		at = time.Now()
		if err = quote(tx, &request, at); err != nil {
			return request, err
		}
	}

	request.ID, request.Attempt = uuid.NewString(), uuid.NewString()
	var balance, reserved, tenantVersion int64
	memberVersion := int64(1)
	var tenantCap, memberCap sql.NullInt64
	if err = tx.QueryRowContext(ctx, "SELECT w.posted,w.reserved,"+EffectiveCap("w.cap")+",w.version FROM wallets w"+
		BudgetRuleJoin("w.tenant", "'tenant'", "$2")+"WHERE w.tenant=$1", request.Tenant, request.Month).
		Scan(&balance, &reserved, &tenantCap, &tenantVersion); err != nil {
		return request, err
	}
	if request.Reserved < 0 {
		return request, ErrWallet
	}
	if balance-reserved < request.Reserved {
		if !request.MeteringOnly {
			return request, ErrWallet
		}
		deficit := request.Reserved - (balance - reserved)
		if deficit > 0 {
			if _, err = tx.ExecContext(ctx, "INSERT INTO wallet_entries(tenant,source,kind,amount,created) VALUES($1,$2,'credit',$3,$4) ON CONFLICT DO NOTHING",
				request.Tenant, "metering-grant:"+request.ID, deficit, at.Unix()); err != nil {
				return request, err
			}
			resCredit, err := tx.ExecContext(ctx, "UPDATE wallets SET posted=posted+$1 WHERE tenant=$2 AND posted<=$3",
				deficit, request.Tenant, int64(1<<63-1)-deficit)
			if err != nil {
				return request, err
			}
			if n, _ := resCredit.RowsAffected(); n != 1 {
				return request, ErrWallet
			}
			balance += deficit
		}
	}
	err = tx.QueryRowContext(ctx, "SELECT "+EffectiveCap("c.cap")+",c.version FROM member_caps c"+
		BudgetRuleJoin("c.tenant", "c.member", "$3")+"WHERE c.tenant=$1 AND c.member=$2", request.Tenant, request.Member, request.Month).
		Scan(&memberCap, &memberVersion)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return request, err
	}
	for _, scope := range []struct {
		subject string
		cap     sql.NullInt64
		reason  error
	}{
		{"tenant", tenantCap, ErrTenant}, {request.Member, memberCap, ErrMember},
	} {
		if _, err = tx.ExecContext(ctx, `INSERT INTO periods(tenant,subject,month) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, request.Tenant, scope.subject, request.Month); err != nil {
			return request, err
		}
		var spent, inFlight int64
		if err = tx.QueryRowContext(ctx, "SELECT spent,reserved FROM periods WHERE tenant=$1 AND subject=$2 AND month=$3", request.Tenant, scope.subject, request.Month).Scan(&spent, &inFlight); err != nil {
			return request, err
		}
		if scope.cap.Valid && (scope.cap.Int64 == 0 || scope.cap.Int64 < spent || scope.cap.Int64-spent < inFlight || scope.cap.Int64-spent-inFlight < request.Reserved) {
			return request, scope.reason
		}
		if _, err = tx.ExecContext(ctx, "UPDATE periods SET reserved=reserved+$1 WHERE tenant=$2 AND subject=$3 AND month=$4", request.Reserved, request.Tenant, scope.subject, request.Month); err != nil {
			return request, err
		}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE wallets SET reserved=reserved+$1 WHERE tenant=$2", request.Reserved, request.Tenant); err != nil {
		return request, err
	}
	request.State = "reserved"
	_, err = tx.ExecContext(ctx, `INSERT INTO usage_requests(id,tenant,member,device,route,month,price_id,input_price,cached_price,output_price,reserved,state,created,idem,body_digest,member_name,department_id,department_name,provider_attempt_id,input_limit,output_limit,sample_run,sample_skill_version,deployment_use_at,desktop_sample,tenant_budget_version,member_budget_version,endpoint,stream,skill_slug,skill_version,skill_invocation_key)
VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,NULLIF($14,''),$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,CASE WHEN $25 THEN 1 ELSE 0 END,$26,$27,$28,CASE WHEN $29 THEN 1 ELSE 0 END,$30,$31,$32)`, request.ID, request.Tenant, request.Member, request.Device, request.Route, request.Month, request.Price.ID, request.Price.Input, request.Price.Cached, request.Price.Output, request.Reserved, request.State, at.Unix(), request.Key, request.Digest, request.MemberName, request.DepartmentID, request.DepartmentName, request.Attempt, request.InputLimit, request.OutputLimit, request.SampleRun, request.SampleSkill, request.DeploymentUseAt, request.DesktopSample, tenantVersion, memberVersion, request.Endpoint, request.Stream, request.SkillSlug, request.SkillVersion, request.SkillInvocationKey)
	if err != nil {
		return request, err
	}
	return request, tx.Commit()
}

// DispatchAuthorized rechecks the admission after potentially slow input counting.
// Only the committed update permits the first call to the billed endpoint.
func (l Ledger) DispatchAuthorized(ctx context.Context, r Request, authorize Authorize) error {
	tx, err := l.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = l.Dialect.Lock(ctx, tx, "tenant", r.Tenant); err != nil {
		return err
	}
	if err = authorize(tx); err != nil {
		return err
	}
	if err = l.Dialect.Lock(ctx, tx, "billing-route", r.Route); err != nil {
		return err
	}
	var paused bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM route_pauses WHERE route=$1 AND tenant IN ($2, ''))", r.Route, r.Tenant).Scan(&paused); err != nil {
		return err
	}
	if paused {
		return ErrPaused
	}
	var incident bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM ledger_incidents WHERE tenant=$1)", r.Tenant).Scan(&incident); err != nil {
		return err
	}
	if incident {
		return ErrReconciliation
	}
	res, err := tx.ExecContext(ctx, "UPDATE usage_requests SET state='dispatched' WHERE id=$1 AND tenant=$2 AND route=$3 AND state='reserved'", r.ID, r.Tenant, r.Route)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return err
		}
		return ErrConflict
	}
	return tx.Commit()
}

// Dispatch persists the point after which an interrupted call may have reached the provider.
func (l Ledger) Dispatch(ctx context.Context, id string) error {
	r, err := l.DB.ExecContext(ctx, "UPDATE usage_requests SET state='dispatched' WHERE id=$1 AND state='reserved'", id)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n != 1 {
		return errors.New("request not reserved")
	}
	return nil
}

func (l Ledger) Unknown(ctx context.Context, id string) error {
	tx, err := l.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = l.MarkUnknown(ctx, tx, id, time.Now(), false); err != nil {
		return err
	}
	return tx.Commit()
}

func (l Ledger) PauseUnknown(ctx context.Context, r Request) error {
	tx, err := l.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = l.Dialect.Lock(ctx, tx, "tenant", r.Tenant); err != nil {
		return err
	}
	if err = l.MarkUnknown(ctx, tx, r.ID, time.Now(), false); err != nil {
		return err
	}
	if err = l.pauseRouteInTx(ctx, tx, r.Tenant, r.Route, r.ID, "uncertified_response", time.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkUnknown preserves the reservation while a certified outcome is absent.
func (l Ledger) MarkUnknown(ctx context.Context, tx *sql.Tx, id string, now time.Time, allowReserved bool) error {
	res, err := tx.ExecContext(ctx, `UPDATE usage_requests SET state='reconciliation_required' WHERE id=$1
		AND (state='dispatched' OR ($2 AND state='reserved'))`, id, allowReserved)
	if err != nil {
		return err
	}
	if count, _ := res.RowsAffected(); count == 0 {
		return nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO usage_settlement_outbox(request_id,tenant,state,created)
		SELECT id,tenant,state,$1 FROM usage_requests WHERE id=$2 ON CONFLICT DO NOTHING`, now.Unix(), id)
	return err
}

type RequestTelemetry struct {
	SkillSlug          string
	SkillVersion       string
	SkillInvocationKey string
	ChannelID          string
	ChannelGroup       string
	SourceKind         string
	Endpoint           string
	Stream             bool
	CacheCreation      int64
	StandardMicro      int64
	WholesaleMicro     int64
	LatencyMS          int64
	TTFTMS             int64
	HTTPStatus         int
	ErrorCode          string
	FailoverAttempts   int
}

type FinishOptions struct {
	OverridePrice  *Price
	SkipRoutePause bool
	Telemetry      *RequestTelemetry
}

func updateRequestTelemetry(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, id string, t RequestTelemetry) error {
	streamInt := 0
	if t.Stream {
		streamInt = 1
	}
	_, err := db.ExecContext(ctx, `UPDATE usage_requests SET
		channel_id=$1, channel_group=$2, source_kind=$3, endpoint=CASE WHEN $4<>'' THEN $4 ELSE endpoint END,
		stream=CASE WHEN $5<>0 THEN $5 ELSE stream END,
		cache_creation_tokens=CASE WHEN $6>0 THEN $6 ELSE cache_creation_tokens END,
		standard_micro=$7, wholesale_micro=$8, latency_ms=$9, ttft_ms=$10,
		http_status=$11, error_code=$12, failover_attempts=$13,
		skill_slug=COALESCE(NULLIF($14,''),skill_slug),
		skill_version=COALESCE(NULLIF($15,''),skill_version),
		skill_invocation_key=COALESCE(NULLIF($16,''),skill_invocation_key)
		WHERE id=$17`,
		t.ChannelID, t.ChannelGroup, t.SourceKind, t.Endpoint, streamInt,
		t.CacheCreation, t.StandardMicro, t.WholesaleMicro, t.LatencyMS, t.TTFTMS,
		t.HTTPStatus, t.ErrorCode, t.FailoverAttempts, t.SkillSlug, t.SkillVersion, t.SkillInvocationKey, id)
	return err
}

// RecordTelemetry persists gateway execution telemetry on a usage_requests row
// (including released or reconciliation_required outcomes).
func (l Ledger) RecordTelemetry(ctx context.Context, id string, t RequestTelemetry) error {
	if id == "" {
		return nil
	}
	return updateRequestTelemetry(ctx, l.DB, id, t)
}

// AbortBeforeDispatch releases a reserved or dispatched hold when the upstream
// rejected the request before executing paid inference (e.g., HTTP 4xx or
// pre-first-byte failure with no ambiguous execution), restoring reserved quota.
func (l Ledger) AbortBeforeDispatch(ctx context.Context, id string) error {
	tx, err := l.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var tenant string
	if l.Dialect == database.PostgreSQL {
		if err = tx.QueryRowContext(ctx, "SELECT tenant FROM usage_requests WHERE id=$1", id).Scan(&tenant); err != nil {
			return err
		}
		if err = l.Dialect.Lock(ctx, tx, "tenant", tenant); err != nil {
			return err
		}
	}
	r := Request{ID: id}
	err = tx.QueryRowContext(ctx, l.Dialect.ForUpdate(`SELECT tenant,member,route,month,reserved,state
		FROM usage_requests WHERE id=$1`), id).Scan(&r.Tenant, &r.Member, &r.Route, &r.Month, &r.Reserved, &r.State)
	if err != nil {
		return err
	}
	switch r.State {
	case "released":
		return nil
	case "settled":
		return ErrUsageConflict
	case "reserved", "dispatched":
		if err = commitOutcome(ctx, tx, r, "released", 0, sql.NullInt64{Valid: true}, nil, time.Now()); err != nil {
			return err
		}
		return tx.Commit()
	default:
		return ErrConflict
	}
}

func (l Ledger) Finish(ctx context.Context, id string, u *Usage, knownNotSent bool) error {
	return l.finish(ctx, id, u, knownNotSent, FinishOptions{})
}

func (l Ledger) FinishWithOptions(ctx context.Context, id string, u *Usage, opts FinishOptions) error {
	return l.finish(ctx, id, u, false, opts)
}

func (l Ledger) finish(ctx context.Context, id string, u *Usage, knownNotSent bool, opts FinishOptions) error {
	tx, err := l.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var r Request
	if l.Dialect == database.PostgreSQL {
		if err = tx.QueryRowContext(ctx, "SELECT tenant FROM usage_requests WHERE id=$1", id).Scan(&r.Tenant); err != nil {
			return err
		}
		if err = l.Dialect.Lock(ctx, tx, "tenant", r.Tenant); err != nil {
			return err
		}
	}
	if err = l.FinishInTxWithOptions(ctx, tx, id, u, knownNotSent, opts, time.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

// FinishInTx applies a certified outcome using the admission's frozen rates.
func (l Ledger) FinishInTx(ctx context.Context, tx *sql.Tx, id string, u *Usage, knownNotSent bool, now time.Time) error {
	return l.FinishInTxWithOptions(ctx, tx, id, u, knownNotSent, FinishOptions{}, now)
}

func (l Ledger) FinishInTxWithOptions(ctx context.Context, tx *sql.Tx, id string, u *Usage, knownNotSent bool, opts FinishOptions, now time.Time) error {
	if u != nil && l.CheckSettlement != nil {
		if err := l.CheckSettlement(ctx, tx); err != nil {
			return err
		}
	}
	r := Request{ID: id}
	var input, cached, output, reasoning sql.NullInt64
	var cacheCreation int64
	var reviewed bool
	err := tx.QueryRowContext(ctx, l.Dialect.ForUpdate(`SELECT tenant,member,route,month,reserved,state,price_id,input_price,cached_price,output_price,
		input_limit,output_limit,input_tokens,cached_tokens,output_tokens,reasoning_tokens,cache_creation_tokens,
		EXISTS(SELECT 1 FROM usage_manual_resolutions WHERE request_id=$1) FROM usage_requests WHERE id=$1`), id).Scan(
		&r.Tenant, &r.Member, &r.Route, &r.Month, &r.Reserved, &r.State, &r.Price.ID, &r.Price.Input, &r.Price.Cached, &r.Price.Output,
		&r.InputLimit, &r.OutputLimit, &input, &cached, &output, &reasoning, &cacheCreation, &reviewed)
	if err != nil {
		return err
	}
	if r.State == "settled" || r.State == "released" {
		if reviewed && u != nil {
			return l.observeReviewedUsage(ctx, tx, r, *u, now)
		}
		if r.State == "settled" && u != nil && input.Valid && cached.Valid && output.Valid && reasoning.Valid &&
			*u != (Usage{Input: input.Int64, Cached: cached.Int64, CacheCreation: cacheCreation, Output: output.Int64, Reasoning: reasoning.Int64}) {
			return ErrUsageConflict
		}
		return nil
	}
	if knownNotSent && r.State != "reserved" {
		return errors.New("dispatch already recorded")
	}
	if !knownNotSent && (r.State == "reserved" || u == nil) {
		return ErrUsage
	}
	if knownNotSent {
		return commitOutcome(ctx, tx, r, "released", 0, sql.NullInt64{Valid: true}, nil, now)
	}
	if opts.OverridePrice != nil {
		if _, pErr := opts.OverridePrice.Charge(*u, false); pErr != nil {
			return pErr
		}
		r.Price = *opts.OverridePrice
		pID := r.Price.ID
		if pID == "" {
			pID = "byok-v1"
		}
		if _, err := tx.ExecContext(ctx, `UPDATE usage_requests SET price_id=$1,input_price=$2,cached_price=$3,output_price=$4 WHERE id=$5`,
			pID, r.Price.Input, r.Price.Cached, r.Price.Output, r.ID); err != nil {
			return err
		}
	}
	calculated, err := l.certifiedChargeWithOptions(ctx, tx, r, *u, opts.SkipRoutePause, now)
	if err != nil {
		return err
	}
	if err = commitOutcome(ctx, tx, r, "settled", min(calculated, r.Reserved), sql.NullInt64{Int64: calculated, Valid: true}, u, now); err != nil {
		return err
	}
	if opts.Telemetry != nil {
		t := *opts.Telemetry
		if t.CacheCreation == 0 && u != nil {
			t.CacheCreation = u.CacheCreation
		}
		if err = updateRequestTelemetry(ctx, tx, r.ID, t); err != nil {
			return err
		}
	}
	return nil
}

func (l Ledger) isDynamicChannelInTx(ctx context.Context, tx *sql.Tx, tenant, route string) bool {
	if tenant == "" || route == "" {
		return false
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT yue_dyn_route_check"); err != nil {
		return false
	}
	var exists bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM dynamic_model_channels WHERE tenant=$1 AND public_name=$2)", tenant, route).Scan(&exists)
	if err != nil {
		_, _ = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT yue_dyn_route_check")
		_, _ = tx.ExecContext(ctx, "RELEASE SAVEPOINT yue_dyn_route_check")
		return false
	}
	_, _ = tx.ExecContext(ctx, "RELEASE SAVEPOINT yue_dyn_route_check")
	return exists
}

func (l Ledger) certifiedCharge(ctx context.Context, tx *sql.Tx, r Request, u Usage, now time.Time) (int64, error) {
	return l.certifiedChargeWithOptions(ctx, tx, r, u, false, now)
}

func (l Ledger) certifiedChargeWithOptions(ctx context.Context, tx *sql.Tx, r Request, u Usage, skipRoutePause bool, now time.Time) (int64, error) {
	calculated, err := r.Price.Charge(u, false)
	if err != nil {
		return 0, err
	}
	if !skipRoutePause && !l.isDynamicChannelInTx(ctx, tx, r.Tenant, r.Route) {
		if calculated > r.Reserved || (r.InputLimit > 0 && u.Input > r.InputLimit) || (r.OutputLimit > 0 && u.Output > r.OutputLimit) {
			err = l.pauseRouteInTx(ctx, tx, r.Tenant, r.Route, r.ID, "certified_limit_exceeded", now)
		}
	}
	return calculated, err
}

func commitOutcome(ctx context.Context, tx *sql.Tx, r Request, state string, amount int64, calculated sql.NullInt64, usage *Usage, now time.Time) error {
	var input, cached, output, reasoning any
	var cacheCreation int64
	if usage != nil {
		input, cached, output, reasoning, cacheCreation = usage.Input, usage.Cached, usage.Output, usage.Reasoning, usage.CacheCreation
	}
	// Manual outcomes need a source for any future audited wallet adjustment,
	// including a zero-charge decision.
	if amount > 0 || (state == "settled" && !calculated.Valid) {
		if _, err := tx.ExecContext(ctx, "INSERT INTO wallet_entries(tenant,source,kind,amount,created) VALUES($1,$2,'usage',$3,$4)", r.Tenant, r.ID, -amount, now.Unix()); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE wallets SET posted=posted-$1,reserved=reserved-$2 WHERE tenant=$3", amount, r.Reserved, r.Tenant); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE periods SET spent=spent+$1,reserved=reserved-$2 WHERE tenant=$3 AND month=$4 AND subject IN ('tenant',$5)", amount, r.Reserved, r.Tenant, r.Month, r.Member); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE usage_requests SET state=$1,amount=$2,calculated=$3,
		input_tokens=$4,cached_tokens=$5,output_tokens=$6,reasoning_tokens=$7,cache_creation_tokens=$8 WHERE id=$9`,
		state, amount, calculated, input, cached, output, reasoning, cacheCreation, r.ID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO usage_settlement_outbox(request_id,tenant,state,amount,calculated,created)
		VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, r.ID, r.Tenant, state, amount, calculated, now.Unix())
	return err
}

func Credit(tx *sql.Tx, tenant, reference string, amount int64) error {
	if amount < 1 || reference == "" {
		return errors.New("invalid credit")
	}
	r, err := tx.Exec("INSERT INTO wallet_entries(tenant,source,kind,amount,created) VALUES($1,$2,'credit',$3,$4) ON CONFLICT DO NOTHING", tenant, reference, amount, time.Now().Unix())
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		var old int64
		if err = tx.QueryRow("SELECT amount FROM wallet_entries WHERE tenant=$1 AND source=$2 AND kind='credit'", tenant, reference).Scan(&old); err != nil {
			return ErrConflict
		}
		if old != amount {
			return ErrConflict
		}
		return nil
	}
	result, err := tx.Exec("UPDATE wallets SET posted=posted+$1 WHERE tenant=$2 AND posted<=$3", amount, tenant, int64(1<<63-1)-amount)
	if err != nil {
		return err
	}
	if n, _ := result.RowsAffected(); n != 1 {
		return errors.New("credit exceeds wallet range")
	}
	return nil
}

// ClearTenantRoutePause removes a route pause entry scoped strictly to tenant and route.
func ClearTenantRoutePause(ctx context.Context, exec interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, tenant, route string) error {
	if route == "" {
		return nil
	}
	_, err := exec.ExecContext(ctx, "DELETE FROM route_pauses WHERE tenant=$1 AND route=$2", tenant, route)
	return err
}
