package management

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/google/uuid"
)

const pricingSchema = `
CREATE TABLE price_versions(
	id TEXT PRIMARY KEY,model TEXT NOT NULL,input_rate TEXT NOT NULL,cached_rate TEXT NOT NULL,output_rate TEXT NOT NULL,
	adapter TEXT NOT NULL,effective_at INTEGER NOT NULL,reason TEXT NOT NULL,created INTEGER NOT NULL,creator TEXT NOT NULL REFERENCES members(id),
	UNIQUE(model,effective_at)
);
`
const meteringVersion = "openai-responses-text-v1"

type priceFields struct {
	Model     string `json:"model_id"`
	Currency  string `json:"currency"`
	Input     string `json:"input_uncached"`
	Cached    string `json:"input_cached"`
	Output    string `json:"output_total"`
	Adapter   string `json:"metering_adapter_version"`
	Effective string `json:"effective_at"`
	Reason    string `json:"reason"`
}
type priceRecord struct {
	ID string `json:"id"`
	priceFields
	Created string `json:"created_at"`
}

func (s *Server) AddPricingOperator(tenant, name, code, email string) error {
	return s.addOperator(tenant, name, "pricing", code, email)
}

func makeModelID(model string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("YUE/model/"+model)).String()
}

func (s *Server) priceAt(ctx context.Context, db queryer, when time.Time) (ledger.Price, error) {
	return s.priceForRoute(ctx, db, s.primaryModel(), when)
}

func (s *Server) priceForRoute(ctx context.Context, db queryer, route modelRoute, when time.Time) (ledger.Price, error) {
	record, err := readActivePrice(ctx, db, route.Name, when)
	if errors.Is(err, sql.ErrNoRows) {
		return route.Price, nil
	}
	return ledger.Price{ID: record.ID, Input: record.Input, Cached: record.Cached, Output: record.Output}, err
}

func readActivePrice(ctx context.Context, db queryer, name string, when time.Time) (priceRecord, error) {
	var record priceRecord
	var effective, created int64
	err := db.QueryRowContext(ctx, `SELECT id,input_rate,cached_rate,output_rate,adapter,effective_at,created
		FROM price_versions WHERE model=$1 AND effective_at<=$2 ORDER BY effective_at DESC LIMIT 1`, name, when.UnixMicro()).
		Scan(&record.ID, &record.Input, &record.Cached, &record.Output, &record.Adapter, &effective, &created)
	record.Model, record.Currency, record.Reason = makeModelID(name), "CNY", "已生效销售价"
	record.Created, record.Effective = at(created), time.UnixMicro(effective).UTC().Format(time.RFC3339Nano)
	return record, err
}

func activePriceRecord(ctx context.Context, db queryer, route modelRoute, when time.Time) (priceRecord, error) {
	record, err := readActivePrice(ctx, db, route.Name, when)
	if !errors.Is(err, sql.ErrNoRows) {
		return record, err
	}
	id := uuid.NewSHA1(uuid.NameSpaceOID, []byte("YUE/model-price/"+route.Name+"/"+route.Price.ID)).String()
	return priceRecord{ID: id, Created: route.Effective, priceFields: priceFields{Model: makeModelID(route.Name), Currency: "CNY",
		Input: route.Price.Input, Cached: route.Price.Cached, Output: route.Price.Output, Adapter: meteringVersion,
		Effective: route.Effective, Reason: "服务初始销售价"}}, nil
}

func (s *Server) pricingRoute(r *http.Request) (modelRoute, error) {
	id := r.URL.Query().Get("model_id")
	if id == "" {
		return s.primaryModel(), nil
	}
	route, ok := s.routeByID(id)
	if !ok {
		return route, notFound
	}
	return route, nil
}

func (s *Server) newPriceVersion(w http.ResponseWriter, r *http.Request, i Identity) error {
	if i.Role != "pricing" {
		return s.auditDenied(w, r, i, "platform.price.publish")
	}
	var q priceFields
	if err := decode(w, r, &q); err != nil {
		return err
	}
	route, configured := s.routeByID(q.Model)
	if !configured {
		return fault{422, "MODEL_UNCONFIGURED", "模型路由尚未配置"}
	}
	now := time.Now()
	from, err := queryTime(q.Effective, time.Time{})
	if err != nil || from.Before(now.Truncate(time.Second)) || from.After(now.AddDate(1, 0, 0)) ||
		q.Currency != "CNY" || q.Adapter != meteringVersion || !bounded(q.Reason, 2000) {
		return invalid
	}
	from = from.Truncate(time.Microsecond)
	p := ledger.Price{Input: q.Input, Cached: q.Cached, Output: q.Output}
	if err = validateRoutePrice(route, p); err != nil {
		return invalid
	}
	return s.mutateStatus(w, r, i, q, 201, func(tx *sql.Tx) (any, error) {
		if err := s.dialect.Lock(r.Context(), tx, "billing-route", route.Name); err != nil {
			return nil, err
		}
		id := uuid.NewString()
		res, err := tx.Exec(`INSERT INTO price_versions(id,model,input_rate,cached_rate,output_rate,adapter,effective_at,reason,created,creator)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT DO NOTHING`, id, route.Name, q.Input, q.Cached, q.Output, q.Adapter,
			from.UnixMicro(), q.Reason, now.Unix(), i.Member)
		if err != nil {
			return nil, err
		}
		if count, _ := res.RowsAffected(); count != 1 {
			return nil, conflict
		}
		q.Effective = from.UTC().Format(time.RFC3339Nano)
		return priceRecord{ID: id, priceFields: q, Created: at(now.Unix())}, auditMutation(tx, w, i, "platform.price.publish", "price_version", id, q.Reason,
			auditField("effective_from", "", q.Effective))
	})
}

func (s *Server) listPriceVersions(w http.ResponseWriter, r *http.Request, i Identity) error {
	if i.Role != "pricing" {
		return denied
	}
	route, err := s.pricingRoute(r)
	if err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id,input_rate,cached_rate,output_rate,adapter,effective_at,reason,created FROM price_versions
		WHERE model=$1 ORDER BY effective_at DESC LIMIT 100`, route.Name)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make([]priceRecord, 0)
	for rows.Next() {
		var v priceRecord
		var from, created int64
		if err = rows.Scan(&v.ID, &v.Input, &v.Cached, &v.Output, &v.Adapter, &from, &v.Reason, &created); err != nil {
			return err
		}
		v.Model, v.Currency, v.Effective, v.Created = makeModelID(route.Name), "CNY", time.UnixMicro(from).UTC().Format(time.RFC3339Nano), at(created)
		items = append(items, v)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	price, err := s.priceForRoute(r.Context(), s.DB, route, time.Now())
	if err != nil {
		return err
	}
	respond(w, 200, map[string]any{"items": items, "model": route.Name, "model_id": makeModelID(route.Name),
		"current_version": price.ID, "metering_adapter_version": meteringVersion})
	return nil
}
