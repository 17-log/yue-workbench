package ledger

const BudgetPolicySchema = `
CREATE TABLE budget_rules (
	id TEXT PRIMARY KEY, tenant TEXT NOT NULL, subject TEXT NOT NULL, effective_month TEXT NOT NULL,
	recurring INTEGER NOT NULL CHECK(recurring IN (0,1)), cap INTEGER CHECK(cap>=0),
	UNIQUE(tenant,subject,effective_month,recurring)
);
ALTER TABLE usage_requests ADD COLUMN tenant_budget_version INTEGER;
ALTER TABLE usage_requests ADD COLUMN member_budget_version INTEGER;
`

// BudgetRuleJoin uses trusted SQL column and placeholder expressions. A rule
// scoped to this month wins over the default, including an explicit null cap.
func BudgetRuleJoin(tenant, subject, period string) string {
	return ` LEFT JOIN budget_rules rule ON rule.id=(
		SELECT r.id FROM budget_rules r WHERE r.tenant=` + tenant + ` AND r.subject=` + subject + `
			AND r.effective_month<=` + period + ` AND (r.recurring=1 OR r.effective_month=` + period + `)
		ORDER BY r.effective_month DESC,r.recurring LIMIT 1) `
}

func EffectiveCap(baseline string) string {
	return `CASE WHEN rule.id IS NULL THEN ` + baseline + ` ELSE rule.cap END`
}
