package management

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v3"
)

// BootstrapChannelConfig describes a declarative model channel entry loaded from
// a JSON or YAML file passed via -channels-file / YUE_CHANNELS_FILE.
type BootstrapChannelConfig struct {
	PublicName      string `yaml:"public_name" json:"public_name"`
	Name            string `yaml:"name" json:"name"`
	DisplayName     string `yaml:"display_name" json:"display_name"`
	ProviderType    string `yaml:"provider_type" json:"provider_type"`
	Provider        string `yaml:"provider" json:"provider"`
	Protocol        string `yaml:"protocol" json:"protocol"`
	UpstreamBaseURL string `yaml:"upstream_base_url" json:"upstream_base_url"`
	BaseURL         string `yaml:"base_url" json:"base_url"`
	URL             string `yaml:"url" json:"url"`
	UpstreamModel   string `yaml:"upstream_model" json:"upstream_model"`
	Model           string `yaml:"model" json:"model"`
	APIKey          string `yaml:"api_key" json:"api_key"`
	APIKeyEnv       string `yaml:"api_key_env" json:"api_key_env"`
	Priority        *int64 `yaml:"priority" json:"priority"`
	Weight          *int64 `yaml:"weight" json:"weight"`
	InputLimit      int64  `yaml:"input_limit" json:"input_limit"`
	OutputLimit     int64  `yaml:"output_limit" json:"output_limit"`
	PriceVersion    string `yaml:"price_version" json:"price_version"`
	InputPrice      string `yaml:"input_price" json:"input_price"`
	CachedPrice     string `yaml:"cached_price" json:"cached_price"`
	OutputPrice     string `yaml:"output_price" json:"output_price"`
	Processor       string `yaml:"processor" json:"processor"`
	Region          string `yaml:"processing_region" json:"processing_region"`
	Retention       string `yaml:"provider_retention" json:"provider_retention"`
	Enabled         *bool  `yaml:"enabled" json:"enabled"`
	AutoGrant       *bool  `yaml:"auto_grant" json:"auto_grant"`
}

// ReadBootstrapChannels loads declarative model channel definitions from a JSON or YAML file.
// Supports both a top-level list and an object with a "channels" key.
func ReadBootstrapChannels(path string) ([]BootstrapChannelConfig, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read channels file: %w", err)
	}
	defer f.Close()
	const maxBytes = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(raw) > maxBytes {
		return nil, errors.New("channels file is unreadable or exceeds 1 MiB limit")
	}

	var list []BootstrapChannelConfig
	if err := yaml.Unmarshal(raw, &list); err != nil || len(list) == 0 {
		var wrapper struct {
			Channels []BootstrapChannelConfig `yaml:"channels" json:"channels"`
		}
		if wErr := yaml.Unmarshal(raw, &wrapper); wErr != nil {
			if err != nil {
				return nil, fmt.Errorf("parse channels file: %w", err)
			}
			return nil, fmt.Errorf("parse channels file: %w", wErr)
		}
		list = wrapper.Channels
	}
	if len(list) > maxModelRoutes*4 {
		return nil, errors.New("channels file exceeds maximum channel limit")
	}
	for i := range list {
		if list[i].PublicName == "" {
			list[i].PublicName = list[i].Name
		}
		if list[i].ProviderType == "" {
			list[i].ProviderType = list[i].Provider
		}
		if list[i].UpstreamBaseURL == "" {
			list[i].UpstreamBaseURL = firstNonEmptyString(list[i].BaseURL, list[i].URL)
		}
		if list[i].UpstreamModel == "" {
			list[i].UpstreamModel = list[i].Model
		}
		if list[i].APIKey == "" && strings.TrimSpace(list[i].APIKeyEnv) != "" {
			list[i].APIKey = os.Getenv(strings.TrimSpace(list[i].APIKeyEnv))
		}
	}
	return list, nil
}

// SyncBootstrapChannels idempotently seeds declarative model channels into the
// first active tenant (skipping channels whose public_name + upstream_base_url
// + upstream_model already exist). Returns the number of newly inserted channels.
func (s *Server) SyncBootstrapChannels(ctx context.Context, channels []BootstrapChannelConfig) (int, error) {
	if len(channels) == 0 {
		return 0, nil
	}
	if err := s.ensureChannelHAMigrated(ctx); err != nil {
		return 0, err
	}
	var tenantID string
	err := s.DB.QueryRowContext(ctx, "SELECT id FROM tenants WHERE active=1 ORDER BY created_at LIMIT 1").Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	inserted := 0
	now := time.Now().Unix()
	for idx, cfg := range channels {
		in := modelChannelInput{
			PublicName:      cfg.PublicName,
			DisplayName:     cfg.DisplayName,
			ProviderType:    cfg.ProviderType,
			Protocol:        cfg.Protocol,
			UpstreamBaseURL: cfg.UpstreamBaseURL,
			UpstreamModel:   cfg.UpstreamModel,
			APIKey:          cfg.APIKey,
			Priority:        cfg.Priority,
			Weight:          cfg.Weight,
			InputLimit:      cfg.InputLimit,
			OutputLimit:     cfg.OutputLimit,
			PriceVersion:    cfg.PriceVersion,
			InputPrice:      cfg.InputPrice,
			CachedPrice:     cfg.CachedPrice,
			OutputPrice:     cfg.OutputPrice,
			Processor:       cfg.Processor,
			Region:          cfg.Region,
			Retention:       cfg.Retention,
			Enabled:         cfg.Enabled,
			AutoGrant:       cfg.AutoGrant,
		}
		whIn, whCa, whOut, err := normalizeChannelInput(s, &in, true)
		if err != nil {
			return 0, fmt.Errorf("bootstrap channel #%d (%q): %w", idx+1, cfg.PublicName, err)
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM dynamic_model_channels
			WHERE tenant=$1 AND public_name=$2 AND upstream_base_url=$3 AND upstream_model=$4)`,
			tenantID, in.PublicName, in.UpstreamBaseURL, in.UpstreamModel).Scan(&exists); err != nil {
			return 0, err
		}
		if exists {
			continue
		}
		keyEnc, err := s.encryptChannelKey(strings.TrimSpace(in.APIKey))
		if err != nil {
			return 0, err
		}
		prio := int64(1)
		if in.Priority != nil {
			prio = *in.Priority
		}
		weight := int64(100)
		if in.Weight != nil {
			weight = *in.Weight
		}
		enabled := 1
		if in.Enabled != nil && !*in.Enabled {
			enabled = 0
		}
		autoGrant := 1
		if in.AutoGrant != nil && !*in.AutoGrant {
			autoGrant = 0
		}
		id := uuid.NewString()
		if _, err := tx.ExecContext(ctx, `INSERT INTO dynamic_model_channels
			(id,tenant,public_name,display_name,provider_type,protocol,upstream_base_url,upstream_model,api_key_enc,
			priority,weight,input_limit,output_limit,price_version,input_price,cached_price,output_price,
			wholesale_input_micro,wholesale_cached_micro,wholesale_output_micro,auto_grant,
			processor,region,retention,enabled,created_at,updated_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$26)`,
			id, tenantID, in.PublicName, in.DisplayName, in.ProviderType, in.Protocol, in.UpstreamBaseURL, in.UpstreamModel, keyEnc,
			prio, weight, in.InputLimit, in.OutputLimit, in.PriceVersion, in.InputPrice, in.CachedPrice, in.OutputPrice,
			whIn, whCa, whOut, autoGrant, in.Processor, in.Region, in.Retention, enabled, now); err != nil {
			return 0, err
		}
		clearDynamicRoutePauseInTx(ctx, tx, tenantID, in.PublicName)
		if enabled == 1 {
			if err := grantDynamicModelWithAutoGrant(ctx, tx, tenantID, makeModelID(in.PublicName), autoGrant != 0); err != nil {
				return 0, err
			}
		}
		inserted++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return inserted, nil
}
