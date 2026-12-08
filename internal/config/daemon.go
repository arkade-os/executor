package config

import (
	"context"
	"fmt"
	"slices"

	delegationapp "github.com/arkade-os/executor/internal/core/application/delegation"
	executionapp "github.com/arkade-os/executor/internal/core/application/execution"
	"github.com/arkade-os/executor/internal/core/application/health"
	"github.com/arkade-os/executor/internal/core/application/registry"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/arkade-os/executor/internal/infrastructure/arkd"
	"github.com/arkade-os/executor/internal/infrastructure/electrum"
	"github.com/arkade-os/executor/internal/infrastructure/postgres"
	grpcserver "github.com/arkade-os/executor/internal/interface/grpc"
	"github.com/arkade-os/executor/internal/interface/grpc/handlers"
	"github.com/arkade-os/executor/templates"
)

// Daemon is the composition root: the services wired to postgres, arkd and electrum behind the gRPC
// server.
type Daemon struct {
	Server  *grpcserver.Server
	closers []func()
}

func NewDaemon(ctx context.Context, cfg Config) (_ *Daemon, err error) {
	d := &Daemon{}
	defer func() {
		if err != nil {
			d.Stop()
		}
	}()
	db, err := postgres.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}
	d.closers = append(d.closers, func() { _ = db.Close() })
	ark, indexer, chain, err := d.connect(cfg)
	if err != nil {
		return nil, err
	}
	arkInfo, err := ark.Info(ctx)
	if err != nil {
		return nil, fmt.Errorf("arkd info: %w", err)
	}
	artifacts, docs := defaultTemplates(cfg)

	reg := registry.NewService(db.Artifacts(), db.Templates(), registry.Limits{
		MaxArtifacts: cfg.MaxArtifacts, MaxTemplates: cfg.MaxTemplates,
		MaxDocumentBytes: cfg.MaxDocumentBytes,
	})
	if err := reg.RegisterDefaults(ctx, artifacts, docs); err != nil {
		return nil, fmt.Errorf("default templates: %w", err)
	}
	delegations := delegationapp.NewService(
		reg,
		db.Delegations(),
		db.Streams(),
		indexer,
		delegation.Signers{
			Operator: arkInfo.SignerPubkey, Deprecated: arkInfo.DeprecatedSigners,
			BatchCosigner: cfg.BatchCosignerKey.PubKey(), ExitDelay: arkInfo.UnilateralExitDelay,
		},
		cfg.SealingKey,
		arkInfo.Network,
		delegationapp.Limits{
			MinDelegationExpiry: cfg.MinDelegationExpiry, MaxDelegations: cfg.MaxDelegations,
			MaxStreamChildren: cfg.MaxStreamChildren, MaxVariablesBytes: cfg.MaxVariablesBytes,
			ExpiryInterval: cfg.ExpiryInterval, PruneAfter: cfg.PruneAfter,
			IdleExpiry: cfg.IdleExpiry, EvictIdleAfter: cfg.EvictIdleAfter,
		},
	)
	delegations.Start(context.Background())
	d.closers = append(d.closers, delegations.Stop)
	execution := executionapp.NewService(
		delegations,
		reg,
		ark,
		indexer,
		chain,
		arkd.NewEmulator(ark),
		cfg.BatchCosignerKey,
		db.Coins(),
		db.Attempts(),
		db.Summaries(),
		executionapp.Limits{
			OffchainConcurrency: cfg.OffchainConcurrency, AttemptTimeout: cfg.AttemptTimeout,
			RetryDelay: cfg.RetryDelay, IntentsPerBatch: cfg.IntentsPerBatch,
			IntentTimeout: cfg.IntentTimeout, Reserve: cfg.Reserve, BanDuration: cfg.BanDuration,
			LandingWindow: cfg.LandingWindow, TemplateMaxFailures: cfg.TemplateMaxFailures,
			LoopStall: cfg.LoopStall, MinBatchExpiry: cfg.MinBatchExpiry,
		},
	)
	if err := execution.Start(context.Background()); err != nil {
		return nil, fmt.Errorf("start execution: %w", err)
	}
	checker := health.NewChecker(db, ark, execution)
	server, err := grpcserver.Listen(
		ctx,
		grpcserver.Options{
			PublicPort: cfg.Port, AdminPort: cfg.AdminPort, PublicRateLimit: cfg.PublicRateLimit,
			PublicRegistry: cfg.PublicRegistry, Status: execution, Health: checker,
		},
		handlers.NewExecutor(
			reg, delegations, execution, cfg.Version,
		),
		handlers.NewAdmin(reg, delegations, execution, checker),
	)
	if err != nil {
		execution.Stop()
		return nil, err
	}
	d.Server = server
	// the loop stops before the server, so nothing moves while the last requests are answered
	d.closers = append(d.closers, server.Stop, execution.Stop)
	return d, nil
}

// Stop runs the closers newest first, so the server stops before the database.
func (d *Daemon) Stop() {
	for _, v := range slices.Backward(d.closers) {
		v()
	}
	d.closers = nil
}

// connect returns the configured stand-ins or dials the URLs.
func (d *Daemon) connect(cfg Config) (ports.Signer, ports.Indexer, ports.ChainWatcher, error) {
	ark, indexer, chain := cfg.Ark, cfg.Indexer, cfg.Chain
	if ark == nil || indexer == nil {
		c, err := arkd.NewClient(cfg.ArkURL)
		if err != nil {
			return nil, nil, nil, err
		}
		d.closers = append(d.closers, c.Close)
		if ark == nil {
			ark = c
		}
		if indexer == nil {
			indexer = c
		}
	}
	if chain == nil {
		c, err := electrum.NewWatcher(cfg.ElectrumURL)
		if err != nil {
			return nil, nil, nil, err
		}
		d.closers = append(d.closers, c.Close)
		chain = c
	}
	return ark, indexer, chain, nil
}

func defaultTemplates(cfg Config) (artifacts, docs map[string][]byte) {
	if !cfg.DefaultTemplates {
		return map[string][]byte{}, map[string][]byte{}
	}
	return templates.Artifacts, templates.Templates
}
