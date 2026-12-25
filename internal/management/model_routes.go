package management

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
)

const maxModelRoutes = 100

var modelNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
var credentialEnvPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,100}$`)

// ModelRouteConfig contains the certified public profile and a gateway-only
// reference to its provider credential. The management process uses the same
// profile without reading the credential environment value.
type ModelRouteConfig struct {
	ModelProcessing
	Name           string `json:"public_name"`
	Display        string `json:"display_name"`
	Responses      string `json:"responses_url"`
	CredentialEnv  string `json:"credential_env"`
	CountInput     bool   `json:"count_input"`
	InputLimit     int64  `json:"input_limit"`
	OutputLimit    int64  `json:"output_limit"`
	Certification  string `json:"certification_reference"`
	PriceID        string `json:"price_version"`
	InputPrice     string `json:"input_cny_per_million"`
	CachedPrice    string `json:"cached_input_cny_per_million"`
	OutputPrice    string `json:"output_cny_per_million"`
	PriceEffective string `json:"price_effective_at"`
}

func ReadModelRoutes(path string) ([]ModelRouteConfig, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot read the model routes file")
	}
	defer f.Close()
	const maxBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return nil, errors.New("cannot read the complete model routes file")
	}
	var config []ModelRouteConfig
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err = d.Decode(&config); err != nil || config == nil || d.Decode(&struct{}{}) != io.EOF {
		return nil, errors.New("model routes must be a single JSON array of certified profiles")
	}
	return config, nil
}

type modelRoute struct {
	Processing                                       ModelProcessing
	Name, Display, Responses, ChatURL, UpstreamModel string
	Protocol, Key, Counter                           string
	InputLimit, OutputLimit                          int64
	Price                                            ledger.Price
	Effective                                        string
	Dynamic                                          bool
}

func openModelRoutes(cfg Config) (map[string]modelRoute, error) {
	if len(cfg.ModelRoutes) >= maxModelRoutes {
		return nil, errors.New("too many certified model routes")
	}
	routes := make(map[string]modelRoute, len(cfg.ModelRoutes))
	if len(cfg.ModelRoutes) > 0 && (cfg.Model == "" || (!cfg.Demo && cfg.Upstream == "")) {
		return nil, errors.New("configure the primary model before adding routes")
	}
	for idx, entry := range cfg.ModelRoutes {
		fail := func() (map[string]modelRoute, error) {
			return nil, fmt.Errorf("invalid certified model profile at position %d", idx+1)
		}
		if !modelNamePattern.MatchString(entry.Name) || !validSkillText(entry.Display, 128) || entry.Name == cfg.Model ||
			(entry.InputLimit < 1 || entry.OutputLimit < 1) || !bounded(entry.Certification, 300) || !bounded(entry.PriceID, 128) || !entry.ModelProcessing.valid() {
			return fail()
		}
		if _, exists := routes[entry.Name]; exists {
			return fail()
		}
		effective, err := queryTime(entry.PriceEffective, time.Time{})
		if err != nil || effective.IsZero() || effective.After(time.Now()) {
			return fail()
		}
		route := modelRoute{Processing: modelProcessingForMode(cfg, entry.ModelProcessing), Name: entry.Name, Display: entry.Display, Responses: entry.Responses, InputLimit: entry.InputLimit,
			OutputLimit: entry.OutputLimit, Effective: effective.UTC().Format(time.RFC3339Nano),
			Price: ledger.Price{ID: entry.PriceID, Input: entry.InputPrice, Cached: entry.CachedPrice, Output: entry.OutputPrice}}
		if err := validateRoutePrice(route, route.Price); err != nil {
			return fail()
		}
		if cfg.Demo {
			if entry.Responses != "" || entry.CredentialEnv != "" || entry.CountInput {
				return fail()
			}
		} else {
			u, err := url.Parse(entry.Responses)
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" ||
				!strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/responses") || !credentialEnvPattern.MatchString(entry.CredentialEnv) {
				return fail()
			}
			if cfg.Mode != "management" {
				route.Key = os.Getenv(entry.CredentialEnv)
				if route.Key == "" {
					return fail()
				}
			}
			route.Counter, err = configureInputCounter(Config{Upstream: entry.Responses, CountUpstreamInput: entry.CountInput, InputLimit: entry.InputLimit})
			if err != nil {
				return fail()
			}
		}
		routes[route.Name] = route
	}
	return routes, nil
}

func validateRoutePrice(route modelRoute, price ledger.Price) error {
	for _, usage := range []ledger.Usage{
		{Input: route.InputLimit, Output: route.OutputLimit},
		{Input: route.InputLimit, Cached: route.InputLimit, Output: route.OutputLimit},
	} {
		if _, err := price.Charge(usage, true); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) primaryModel() modelRoute {
	return modelRoute{Processing: modelProcessingForMode(s.Config, s.Config.PrimaryProcessing), Name: s.Config.Model, Display: s.Config.Model, Responses: s.Config.Upstream,
		Key: s.Config.UpstreamKey, Counter: s.inputCounter, InputLimit: s.Config.InputLimit,
		OutputLimit: s.Config.OutputLimit, Price: s.Config.Price, Effective: at(0)}
}

func (s *Server) modelRoute(name string) (modelRoute, bool) {
	if name != "" && name == s.Config.Model && (s.Config.Demo || s.Config.Upstream != "") {
		return s.primaryModel(), true
	}
	route, ok := s.modelRoutes[name]
	return route, ok
}

func (s *Server) registeredModels() []modelRoute {
	var models []modelRoute
	if primary, ok := s.modelRoute(s.Config.Model); ok {
		models = append(models, primary)
	}
	for _, route := range s.modelRoutes {
		models = append(models, route)
	}
	slices.SortFunc(models, func(a, b modelRoute) int { return strings.Compare(a.Name, b.Name) })
	return models
}

func (s *Server) routeByID(id string) (modelRoute, bool) {
	for _, route := range s.registeredModels() {
		if makeModelID(route.Name) == id {
			return route, true
		}
	}
	return modelRoute{}, false
}
