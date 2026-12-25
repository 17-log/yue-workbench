package management

import (
	"context"
	"net/http"
	"time"

	"github.com/17-log/yue-workbench/internal/database"
)

var billingStorageUnavailable = fault{http.StatusServiceUnavailable, "BILLING_STORAGE_UNAVAILABLE", "收费账本的同步持久化暂不可用，请联系企业 IT"}

func (s *Server) requireBillingStorage(ctx context.Context, conn queryer) error {
	if !s.Config.RequireDurableBilling {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if s.dialect != database.PostgreSQL || !database.BillingStorageReady(ctx, conn) {
		return billingStorageUnavailable
	}
	return nil
}
