package agent

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

// ReportDeployment reports the local probe outcome and coarse environment categories.
// The continuation code is sent only to the selected portal and stays in memory.
func ReportDeployment(ctx context.Context, dir, address, code string) (Report, error) {
	return ReportDeploymentWithOptions(ctx, dir, address, code, false)
}

func ReportDeploymentWithOptions(ctx context.Context, dir, address, code string, allowHTTP bool) (Report, error) {
	return reportDeploymentWithClient(ctx, dir, address, code, allowHTTP, makeAgentHTTPClient())
}

func reportDeploymentWithClient(ctx context.Context, dir, address, code string, allowHTTP bool, client *http.Client) (Report, error) {
	local := Probe(ctx, dir)
	portal, err := allowedURLWithHTTP(address, false, allowHTTP)
	if err != nil {
		return local, err
	}
	id, signature, ok := strings.Cut(code, ".")
	decoded, decodeErr := base64.RawURLEncoding.Strict().DecodeString(signature)
	if _, err = uuid.Parse(id); !ok || err != nil || decodeErr != nil || len(decoded) != 32 {
		return local, errors.New("DEPLOYMENT_CODE_INVALID: 请从工作台复制本次部署的接续码")
	}
	local.DeploymentID = id
	if client == nil {
		client = makeAgentHTTPClient()
	}
	a := Agent{Client: client, State: State{Portal: portal, AllowHTTP: allowHTTP}}
	file := ""
	route := "unknown"
	if local.Result == "candidate" {
		absolute, _, e := stateDirectory(dir)
		if e != nil {
			return local, e
		}
		file = filepath.Join(absolute, "deployment-"+protocol.SHA([]byte(portal+"\x00"+id))+".json")
		endpoint := a.portalEndpoint(ctx, portal)
		route = endpoint.Route
		if err = endpoint.deploymentError(); err != nil {
			var diagnostic networkDiagnosticError
			if errors.As(err, &diagnostic) {
				local.issue("blocked", diagnostic.Code, protocol.NetworkIssue(diagnostic.Code))
			}
		}
	}
	arch := local.NativeArch
	if arch == "amd64" {
		arch = "x64"
	}
	report := protocol.DeploymentPrecheck{OS: local.OS, Arch: arch, Build: local.Build, Agent: local.Agent, Result: local.Result,
		Code: local.Code, Account: local.Account, Network: route}
	if file != "" && local.Result == "candidate" {
		var pending protocol.DeploymentPrecheck
		if readJSON(file, &pending) == nil {
			if _, err = a.call(ctx, http.MethodPost, "/api/v1/deployment-precheck", code, pending, nil); err != nil {
				return local, err
			}
			if err = os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
				return local, err
			}
		}
	}
	var receipt protocol.DeploymentPrecheck
	status, err := a.call(ctx, http.MethodPost, "/api/v1/deployment-precheck", code, report, &receipt)
	if err != nil {
		if file != "" && local.Result == "blocked" && (status == 0 || status >= 500) {
			if saveErr := os.MkdirAll(filepath.Dir(file), 0700); saveErr == nil {
				_ = writeJSON(file, report)
			}
		}
		return local, err
	}
	if receipt.Result == "unsupported" && receipt.Code == "INSTALLER_TARGET_MISMATCH" {
		local.issue("unsupported", receipt.Code, protocol.DeploymentIssue(receipt.Code))
	}
	if receipt.Result != local.Result || receipt.Code != local.Code || receipt.OS != report.OS || receipt.Build != report.Build ||
		receipt.Arch != report.Arch || receipt.Agent != report.Agent || receipt.Account != report.Account || receipt.Network != report.Network {
		return local, errors.New("DEPLOYMENT_PRECHECK_RECEIPT_INVALID")
	}
	return local, nil
}
