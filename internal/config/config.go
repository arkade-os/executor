package config

import (
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	delegationapp "github.com/arkade-os/executor/internal/core/application/delegation"
	executionapp "github.com/arkade-os/executor/internal/core/application/execution"
	"github.com/arkade-os/executor/internal/core/application/registry"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/btcsuite/btcd/btcec/v2"
)

const envPrefix = "EXECUTOR_"

type Config struct {
	Version          string
	DatabaseURL      string
	ArkURL           string
	ElectrumURL      string
	Port             int
	AdminPort        int
	Registry         registry.Limits
	Delegations      delegationapp.Limits
	Execution        executionapp.Limits
	PublicRateLimit  int  // requests per second per client address on the public port, 0 for none
	PublicRegistry   bool // the public port registers artifacts and templates too
	LogLevel         int
	DefaultTemplates bool
	BatchCosignerKey *btcec.PrivateKey
	SealingKey       *btcec.PrivateKey // nil refuses templates with secrets

	// Ark, Indexer and Chain replace the clients dialled from the URLs; tests set them.
	Ark     ports.Signer
	Indexer ports.Indexer
	Chain   ports.ChainWatcher
}

// Default is what Load starts from before reading the environment.
func Default() Config {
	return Config{
		Port: 7080, AdminPort: 7081, PublicRateLimit: 5, LogLevel: 4, DefaultTemplates: true,
		Registry: registry.Limits{
			MaxArtifacts: 1000, MaxTemplates: 1000, MaxDocumentBytes: 1 << 20,
		},
		Delegations: delegationapp.Limits{
			MinDelegationExpiry: 24 * time.Hour, MaxDelegations: 500000, MaxStreamChildren: 10000,
			MaxVariablesBytes: 4096, ExpiryInterval: time.Minute, PruneAfter: 30 * 24 * time.Hour,
			IdleExpiry: 7 * 24 * time.Hour, EvictIdleAfter: time.Hour,
		},
		Execution: executionapp.Limits{
			OffchainConcurrency: 8, AttemptTimeout: time.Minute, RetryDelay: time.Minute,
			IntentsPerBatch: 128, IntentTimeout: 5 * time.Minute, MinBatchExpiry: 512 * time.Second,
			Reserve: 15 * time.Minute, BanDuration: 5 * time.Minute,
			LandingWindow: 5 * time.Minute, TemplateMaxFailures: 10, LoopStall: 2 * time.Minute,
		},
	}
}

func Load() (Config, error) {
	cfg := Default()
	cfg.DatabaseURL = os.Getenv(envPrefix + "DATABASE_URL")
	cfg.ArkURL = os.Getenv(envPrefix + "ARK_URL")
	cfg.ElectrumURL = os.Getenv(envPrefix + "ELECTRUM_URL")
	for name, value := range map[string]string{
		"DATABASE_URL": cfg.DatabaseURL, "ARK_URL": cfg.ArkURL, "ELECTRUM_URL": cfg.ElectrumURL,
	} {
		if value == "" {
			return Config{}, fmt.Errorf("%s%s is required", envPrefix, name)
		}
	}
	for _, f := range []struct {
		name string
		dst  *int
	}{
		{"PORT", &cfg.Port},
		{"ADMIN_PORT", &cfg.AdminPort},
		{"MAX_ARTIFACTS", &cfg.Registry.MaxArtifacts},
		{"MAX_TEMPLATES", &cfg.Registry.MaxTemplates},
		{"MAX_DOCUMENT_BYTES", &cfg.Registry.MaxDocumentBytes},
		{"MAX_DELEGATIONS", &cfg.Delegations.MaxDelegations},
		{"MAX_STREAM_CHILDREN", &cfg.Delegations.MaxStreamChildren},
		{"MAX_VARIABLES_BYTES", &cfg.Delegations.MaxVariablesBytes},
		{"OFFCHAIN_CONCURRENCY", &cfg.Execution.OffchainConcurrency},
		{"INTENTS_PER_BATCH", &cfg.Execution.IntentsPerBatch},
		{"TEMPLATE_MAX_FAILURES", &cfg.Execution.TemplateMaxFailures},
		{"PUBLIC_RATE_LIMIT", &cfg.PublicRateLimit},
		{"LOG_LEVEL", &cfg.LogLevel},
	} {
		v, err := envInt(f.name, *f.dst)
		if err != nil {
			return Config{}, err
		}
		*f.dst = v
	}
	if cfg.Port == cfg.AdminPort {
		return Config{}, fmt.Errorf("%sADMIN_PORT must differ from %sPORT", envPrefix, envPrefix)
	}
	var err error
	for _, f := range []struct {
		name string
		dst  *time.Duration
	}{
		{"MIN_DELEGATION_EXPIRY", &cfg.Delegations.MinDelegationExpiry},
		{"EXPIRY_INTERVAL", &cfg.Delegations.ExpiryInterval},
		{"PRUNE_AFTER", &cfg.Delegations.PruneAfter},
		{"IDLE_DELEGATION_EXPIRY", &cfg.Delegations.IdleExpiry},
		{"EVICT_IDLE_AFTER", &cfg.Delegations.EvictIdleAfter},
		{"ATTEMPT_TIMEOUT", &cfg.Execution.AttemptTimeout},
		{"RETRY_DELAY", &cfg.Execution.RetryDelay},
		{"INTENT_TIMEOUT", &cfg.Execution.IntentTimeout},
		{"MIN_BATCH_EXPIRY", &cfg.Execution.MinBatchExpiry},
		{"RESERVE", &cfg.Execution.Reserve},
		{"BAN_DURATION", &cfg.Execution.BanDuration},
		{"LANDING_WINDOW", &cfg.Execution.LandingWindow},
		{"LOOP_STALL", &cfg.Execution.LoopStall},
	} {
		v, err := envDuration(f.name, *f.dst)
		if err != nil {
			return Config{}, err
		}
		*f.dst = v
	}
	if cfg.Execution.IntentsPerBatch < 1 {
		return Config{}, fmt.Errorf("%sINTENTS_PER_BATCH must be at least 1", envPrefix)
	}
	if cfg.Execution.TemplateMaxFailures < 1 {
		return Config{}, fmt.Errorf("%sTEMPLATE_MAX_FAILURES must be at least 1", envPrefix)
	}
	if cfg.Execution.Reserve < 2*cfg.Execution.IntentTimeout {
		return Config{}, fmt.Errorf(
			"%sRESERVE must be at least twice %sINTENT_TIMEOUT", envPrefix, envPrefix,
		)
	}
	if cfg.DefaultTemplates, err = envBool("DEFAULT_TEMPLATES", cfg.DefaultTemplates); err != nil {
		return Config{}, err
	}
	if cfg.PublicRegistry, err = envBool("PUBLIC_REGISTRY", cfg.PublicRegistry); err != nil {
		return Config{}, err
	}
	for _, f := range []struct {
		name string
		dst  **btcec.PrivateKey
	}{
		{"BATCH_COSIGNER_KEY", &cfg.BatchCosignerKey}, {"SEALING_KEY", &cfg.SealingKey},
	} {
		value := os.Getenv(envPrefix + f.name)
		if value == "" {
			return Config{}, fmt.Errorf("%s%s is required", envPrefix, f.name)
		}
		if *f.dst, err = parseKey(f.name, value); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}

func parseKey(env, value string) (*btcec.PrivateKey, error) {
	raw, err := hex.DecodeString(strings.TrimSpace(value))
	if err != nil || len(raw) != 32 {
		return nil, fmt.Errorf("%s%s must be 32 bytes hex", envPrefix, env)
	}
	var scalar btcec.ModNScalar
	if scalar.SetByteSlice(raw) || scalar.IsZero() {
		return nil, fmt.Errorf("%s%s must be a valid scalar", envPrefix, env)
	}
	return btcec.PrivKeyFromScalar(&scalar), nil
}

func envDuration(name string, def time.Duration) (time.Duration, error) {
	raw := os.Getenv(envPrefix + name)
	if raw == "" {
		return def, nil
	}
	v, err := time.ParseDuration(raw)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("%s%s must be a non-negative duration", envPrefix, name)
	}
	return v, nil
}

func envInt(name string, def int) (int, error) {
	raw := os.Getenv(envPrefix + name)
	if raw == "" {
		return def, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("%s%s must be a non-negative integer", envPrefix, name)
	}
	return v, nil
}

func envBool(name string, def bool) (bool, error) {
	raw := os.Getenv(envPrefix + name)
	if raw == "" {
		return def, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s%s must be true or false", envPrefix, name)
	}
	return v, nil
}
