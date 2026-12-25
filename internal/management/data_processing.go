package management

import (
	"net/http"
	"strings"
	"unicode"
)

// ModelProcessing contains public descriptions taken from a model's approved
// service terms. Gateway endpoint URLs and credentials are separate fields.
type ModelProcessing struct {
	Processor string `json:"processor"`
	Region    string `json:"processing_region"`
	Retention string `json:"provider_retention"`
}

func validProcessingLabel(value string, max int) bool {
	return value == "" || (bounded(value, max) && strings.IndexFunc(value, unicode.IsControl) < 0)
}

func (v ModelProcessing) valid() bool {
	return validProcessingLabel(v.Processor, 200) && validProcessingLabel(v.Region, 200) && validProcessingLabel(v.Retention, 300)
}

func modelProcessingForMode(cfg Config, processing ModelProcessing) ModelProcessing {
	if cfg.Demo {
		return ModelProcessing{Processor: "演练工作台内的合成模型", Region: "当前演练服务", Retention: "演练模式无第三方模型服务商"}
	}
	return processing
}

type processingModel struct {
	ModelProcessing
	Name    string `json:"public_name"`
	Display string `json:"display_name"`
}

func (s *Server) dataProcessing(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) {
		return denied
	}
	ctx := r.Context()
	tx, err := s.usageReadTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	grants, err := s.modelAccess(ctx, tx, i.Tenant, i.Member)
	if err != nil {
		return err
	}
	var region string
	if err := tx.QueryRowContext(ctx, "SELECT service_region FROM tenants WHERE id=$1", i.Tenant).Scan(&region); err != nil {
		return err
	}
	models := make([]processingModel, 0)
	registered, err := s.registeredModelsForTenant(ctx, tx, i.Tenant)
	if err != nil {
		return err
	}
	for _, route := range registered {
		if grants.permits(makeModelID(route.Name), i.Member) {
			models = append(models, processingModel{ModelProcessing: route.Processing, Name: route.Name, Display: route.Display})
		}
	}
	operator := s.Config.ProcessingOperator
	if s.Config.Demo {
		operator = "本机演练工作台"
	} else if operator == "" && s.Config.SelfHosted {
		operator = i.TenantName + "（企业自部署）"
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, http.StatusOK, map[string]any{
		"operator": operator, "service_region": region, "models": models,
	})
	return nil
}
