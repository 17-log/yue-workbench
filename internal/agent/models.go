package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"
)

var ErrModelChoiceRequired = errors.New("MODEL_CHOICE_REQUIRED: 配置的模型当前不可用，请选择一个获准的模型")
var errModelGatewayUnapproved = errors.New("MODEL_GATEWAY_UNAPPROVED: 请同步设备任务以核对网关")
var errNoAvailableModel = errors.New("MODEL_NOT_ALLOWED: 当前没有可用的企业模型，请联系管理员核对模型授权与服务状态")

func (a *Agent) AvailableModels(ctx context.Context) ([]string, error) {
	_, models, err := a.modelCatalog(ctx)
	return models, err
}

func (a *Agent) modelCatalog(ctx context.Context) (string, []string, error) {
	if a.State.Device == "" {
		return "", nil, errors.New("DEVICE_NOT_BOUND: 请先连接工作台")
	}
	preferred, gateway, err := a.configuredModel()
	if err != nil {
		return "", nil, err
	}
	if gateway != a.State.ApprovedGateway {
		return "", nil, errModelGatewayUnapproved
	}
	if !a.State.ModelExpiry.After(time.Now()) {
		return "", nil, errors.New("MODEL_CREDENTIAL_EXPIRED: 请先同步工作台")
	}
	token, err := a.loadToken(a.State.Device, "model")
	if err != nil {
		return "", nil, errors.New("MODEL_CREDENTIAL_MISSING: 请先同步工作台")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gateway+"/models", nil)
	if err != nil {
		return "", nil, errGatewayUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := a.Client.Do(req)
	if err != nil {
		return "", nil, errGatewayUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return "", nil, errors.New("MODEL_CREDENTIAL_EXPIRED: 请先同步工作台")
	}
	var list struct {
		Object string `json:"object"`
		Models []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&list) != nil ||
		list.Object != "list" || list.Models == nil || len(list.Models) > 100 {
		return "", nil, errors.New("MODEL_CATALOG_UNAVAILABLE: 暂时无法读取授权模型，请刷新或联系管理员")
	}
	models := make([]string, 0, len(list.Models))
	for _, item := range list.Models {
		if item.ID != "" {
			models = append(models, item.ID)
		}
	}
	return preferred, models, nil
}

func selectAuthorizedModel(preferred, requested string, models []string) (string, error) {
	switch {
	case requested != "":
		if slices.Contains(models, requested) {
			return requested, nil
		}
		return "", errors.New("MODEL_NOT_ALLOWED: 所选模型当前不可用")
	case slices.Contains(models, preferred):
		return preferred, nil
	case len(models) == 1:
		return models[0], nil
	case len(models) == 0:
		return "", errNoAvailableModel
	default:
		return "", ErrModelChoiceRequired
	}
}

func (a *Agent) LaunchModel(ctx context.Context, name string) error {
	return a.launch(ctx, name)
}
