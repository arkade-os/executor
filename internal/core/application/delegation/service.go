package delegation

import (
	"context"
	"encoding/hex"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/executor/internal/core/application/registry"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	registrydomain "github.com/arkade-os/executor/internal/core/domain/registry"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/arkade-os/executor/pkg/template/ecies"
	"github.com/btcsuite/btcd/btcec/v2"
	log "github.com/sirupsen/logrus"
)

type Limits struct {
	MinDelegationExpiry time.Duration
	MaxDelegations      int
	MaxStreamChildren   int           // active delegations the streams spawned, counted apart from MaxDelegations
	MaxVariablesBytes   int           // of a client delegation; zero for no cap
	ExpiryInterval      time.Duration // how often delegations past their expiry are marked
	PruneAfter          time.Duration // how long after expiry a spawned or unfunded delegation is deleted; zero keeps them
	IdleExpiry          time.Duration // how long a client delegation that never held a coin lives; zero keeps them
	EvictIdleAfter      time.Duration // at the cap, the age a never-funded one is deleted at; zero keeps it
}

const (
	idleExpiryBatch = 1000
	evictionBatch   = 100
)

type Capacity struct {
	Clients, Spawned                       Cap
	ClientsHoldingCoin, ClientsNeverFunded int64
}

type Cap struct {
	Active, Max      int64
	Evicted, Refused uint64
}

type Info struct {
	Network          string
	BatchCosignerKey string
	OperatorKey      string
	SealingKey       string // empty without a sealing key
}

type Service struct {
	registry    *registry.Service
	delegations delegation.DelegationRepository
	streams     delegation.StreamRepository
	indexer     ports.Indexer
	signers     delegation.Signers
	sealing     *btcec.PrivateKey // opens a template's secrets
	network     arklib.Network
	info        Info
	limits      Limits
	onChange    func(delegation.Delegation)
	addMu       sync.Mutex // one add at a time, so the fingerprint and cap checks hold
	evictions   struct{ retryIdleAt, retrySettledAt time.Time }
	tallies     struct{ clients, spawned tally }
	changed     chan struct{}
	stop        context.CancelFunc
	wg          sync.WaitGroup
}

// Instance is a delegation's template filled with its variables and keys.
type Instance struct {
	Delegation *delegation.Delegation
	Template   *template.Instance
	Type       template.Type
	// Disabled tells not to run it: its template is switched off, by the operator or by its
	// failures, or arkd no longer accepts a signer key its contracts are built on.
	Disabled bool
}

func NewService(
	registry *registry.Service, delegations delegation.DelegationRepository,
	streams delegation.StreamRepository, indexer ports.Indexer, signers delegation.Signers,
	sealing *btcec.PrivateKey, network arklib.Network, limits Limits,
) *Service {
	s := &Service{
		registry:    registry,
		delegations: delegations,
		streams:     streams,
		indexer:     indexer,
		signers:     signers,
		sealing:     sealing,
		network:     network,
		limits:      limits,
		changed:     make(chan struct{}, 1),
	}
	s.info = Info{
		Network:          network.Name,
		BatchCosignerKey: hex.EncodeToString(signers.BatchCosigner.SerializeCompressed()),
		OperatorKey:      hex.EncodeToString(signers.Operator.SerializeCompressed()),
	}
	if sealing != nil {
		s.info.SealingKey = hex.EncodeToString(sealing.PubKey().SerializeCompressed())
	}
	return s
}

// RegisterDelegation binds a template to variables. addresses are the input addresses the client
// derived, which name the signer keys of its contract; none asks for arkd's current signer key.
func (s *Service) RegisterDelegation(
	ctx context.Context, templateID string, variables map[string]string, addresses []string,
	expiresAt *time.Time,
) (*delegation.Delegation, error) {
	tmpl, err := s.registry.Usable(ctx, templateID)
	if err != nil {
		return nil, err
	}

	d, err := delegation.NewDelegation(delegation.DelegationParams{
		Template: tmpl, Variables: variables, MaxVariablesBytes: s.limits.MaxVariablesBytes,
		ExpiresAt: expiresAt, Now: time.Now(), MinExpiry: s.limits.MinDelegationExpiry,
		Signers: s.signers, Addresses: addresses, Decrypt: s.decryptFor(templateID),
		Network: s.network,
	})
	if err != nil {
		return nil, err
	}
	created, err := s.add(ctx, d, s.limits.MaxDelegations)
	if err != nil {
		return nil, err
	}
	log.WithFields(log.Fields{
		"id": created.ID, "addresses": addressesOf(created), "template": created.TemplateID,
	}).Info("delegation registered")
	s.notify(*created)
	return created, nil
}

func (s *Service) OnChange(fn func(delegation.Delegation)) { s.onChange = fn }

func (s *Service) Instance(ctx context.Context, id int64) (*Instance, error) {
	d, err := s.delegations.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	stored, tmpl, err := s.registry.Parsed(ctx, d.TemplateID)
	if err != nil {
		return nil, err
	}
	inst, keys, err := d.Instantiate(tmpl, s.signers, s.decryptFor(d.TemplateID))
	if err != nil {
		return nil, err
	}
	return &Instance{
		Delegation: d, Template: inst, Type: tmpl.Type(),
		Disabled: stored.Status != registrydomain.TemplateStatusActive ||
			!s.signers.Accepts(keys, tmpl.Type(), time.Now()),
	}, nil
}

func (s *Service) Capacity(ctx context.Context, withHoldings bool) (Capacity, error) {
	var u delegation.Usage
	var err error
	if withHoldings {
		u, err = s.delegations.Usage(ctx)
	} else {
		u.Clients, u.Spawned, err = s.delegations.CountActive(ctx)
	}
	if err != nil {
		return Capacity{}, err
	}
	return Capacity{
		Clients:            s.tallies.clients.cap(u.Clients, s.limits.MaxDelegations),
		Spawned:            s.tallies.spawned.cap(u.Spawned, s.limits.MaxStreamChildren),
		ClientsHoldingCoin: u.ClientsHoldingCoin, ClientsNeverFunded: u.ClientsNeverFunded,
	}, nil
}

func (s *Service) GetDelegation(ctx context.Context, id int64) (*delegation.Delegation, error) {
	return s.delegations.Get(ctx, id)
}

func (s *Service) GetDelegationByAddress(
	ctx context.Context, address string,
) (*delegation.Delegation, error) {
	return s.delegations.GetByAddress(ctx, address)
}

func (s *Service) CancelDelegation(ctx context.Context, id int64) error {
	return s.transition(ctx, id, "cancelled", (*delegation.Delegation).Cancel)
}

func (s *Service) ResumeDelegation(ctx context.Context, id int64) error {
	return s.transition(ctx, id, "resumed", (*delegation.Delegation).Resume)
}

func (s *Service) ListDelegations(
	ctx context.Context, f delegation.ListFilter,
) ([]delegation.Delegation, error) {
	return s.delegations.List(ctx, f)
}

func (s *Service) ExpireDelegations(ctx context.Context, now time.Time) (int, error) {
	expired, err := s.delegations.Expire(ctx, now)
	if err != nil {
		return 0, err
	}
	if len(expired) > 0 {
		log.WithField("count", len(expired)).Info("delegations expired")
	}
	for _, d := range expired {
		s.notify(d)
	}
	count := len(expired)
	if s.limits.IdleExpiry > 0 {
		idle, err := s.delegations.ExpireIdle(ctx, now.Add(-s.limits.IdleExpiry), idleExpiryBatch)
		if err != nil {
			return count, err
		}
		if len(idle) > 0 {
			log.WithField("count", len(idle)).Info("idle delegations expired")
		}
		for _, d := range idle {
			s.notify(d)
		}
		count += len(idle)
	}
	if s.limits.PruneAfter > 0 {
		pruned, err := s.delegations.Prune(ctx, now.Add(-s.limits.PruneAfter))
		if err != nil {
			return count, err
		}
		if pruned > 0 {
			log.WithField("count", pruned).Info("spawned delegations pruned")
		}
	}
	if s.limits.PruneAfter > 0 && s.limits.IdleExpiry > 0 {
		pruned, err := s.delegations.PruneIdle(ctx, now.Add(-s.limits.PruneAfter))
		if err != nil {
			return count, err
		}
		if pruned > 0 {
			log.WithField("count", pruned).Info("idle delegations pruned")
		}
	}
	return count, nil
}

// Start runs ExpireDelegations every ExpiryInterval and follows arkd's transactions while a stream
// is active, until Stop or ctx ends.
func (s *Service) Start(ctx context.Context) {
	ctx, s.stop = context.WithCancel(ctx)
	s.wg.Go(func() {
		ticker := time.NewTicker(s.limits.ExpiryInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if _, err := s.ExpireDelegations(ctx, now); err != nil && ctx.Err() == nil {
					log.WithError(err).Error("expire delegations")
				}
			}
		}
	})
	if s.indexer != nil {
		s.wg.Go(func() {
			s.followTransactions(ctx)
		})
	}
}

func (s *Service) Stop() {
	if s.stop == nil {
		return
	}
	s.stop()
	s.wg.Wait()
}

func (s *Service) Info() Info { return s.info }

func (s *Service) decryptFor(templateID string) func([]byte) ([]byte, error) {
	if s.sealing == nil {
		return nil
	}
	return func(ciphertext []byte) ([]byte, error) {
		return ecies.Decrypt(s.sealing, ciphertext, templateID)
	}
}

func (s *Service) add(
	ctx context.Context, d *delegation.Delegation, max int,
) (*delegation.Delegation, error) {
	var evicted []delegation.Delegation
	defer func() {
		for _, e := range evicted {
			s.notify(e)
		}
	}()
	s.addMu.Lock()
	defer s.addMu.Unlock()
	newest, err := s.delegations.GetByFingerprint(ctx, d.Fingerprint, d.Scripts())
	switch {
	case err == nil && newest.Status == delegation.StatusActive:
		return newest, nil
	case err == nil && newest.Status == delegation.StatusCancelled:
		return nil, delegation.ErrBlocked
	case err != nil && !errors.Is(err, delegation.ErrDelegationNotFound):
		return nil, err
	}
	t := &s.tallies.clients
	if d.StreamID != 0 {
		t = &s.tallies.spawned
	}
	evicted, err = s.makeRoom(ctx, d.StreamID != 0, max, time.Now())
	t.evicted.Add(uint64(len(evicted)))
	if errors.Is(err, delegation.ErrCapReached) {
		t.refused.Add(1)
	}
	if err != nil {
		return nil, err
	}
	if err := s.delegations.AddOrUpdate(ctx, d); err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Service) makeRoom(
	ctx context.Context, spawned bool, max int, now time.Time,
) ([]delegation.Delegation, error) {
	if max <= 0 {
		return nil, nil
	}
	active, children, err := s.delegations.CountActive(ctx)
	if err != nil {
		return nil, err
	}
	if spawned {
		active = children
	}
	if active < int64(max) {
		return nil, nil
	}
	evicted, err := s.evict(ctx, spawned, now)
	if err != nil {
		return nil, err
	}
	if active-int64(len(evicted)) >= int64(max) {
		return evicted, delegation.ErrCapReached
	}
	return evicted, nil
}

func (s *Service) evict(
	ctx context.Context, spawned bool, now time.Time,
) ([]delegation.Delegation, error) {
	after, retryAt := s.limits.EvictIdleAfter, &s.evictions.retryIdleAt
	evict := s.delegations.EvictIdle
	if spawned {
		after, retryAt = s.limits.ExpiryInterval, &s.evictions.retrySettledAt
		evict = s.delegations.ExpireSettled
	}
	if after <= 0 || now.Before(*retryAt) {
		return nil, nil
	}
	evicted, err := evict(ctx, now.Add(-after), evictionBatch)
	if err != nil {
		return nil, err
	}
	if len(evicted) < evictionBatch {
		*retryAt = now.Add(s.limits.ExpiryInterval)
	}
	if len(evicted) == 0 {
		return nil, nil
	}
	for i := range evicted {
		evicted[i].Status = delegation.StatusExpired
	}
	log.WithFields(log.Fields{"count": len(evicted), "spawned": spawned}).
		Warn("cap reached: delegations without a coin evicted")
	return evicted, nil
}

func (s *Service) transition(
	ctx context.Context, id int64, verb string, step func(*delegation.Delegation) error,
) error {
	d, err := s.delegations.Get(ctx, id)
	if err != nil {
		return err
	}
	if err := step(d); err != nil {
		return err
	}
	if err := s.delegations.AddOrUpdate(ctx, d); err != nil {
		return err
	}
	log.WithField("id", id).Info("delegation " + verb)
	s.notify(*d)
	return nil
}

func (s *Service) notify(d delegation.Delegation) {
	if s.onChange != nil {
		s.onChange(d)
	}
}

type tally struct{ evicted, refused atomic.Uint64 }

func (t *tally) cap(active int64, max int) Cap {
	return Cap{
		Active: active, Max: int64(max), Evicted: t.evicted.Load(), Refused: t.refused.Load(),
	}
}

func addressesOf(d *delegation.Delegation) []string {
	out := make([]string, 0, len(d.Inputs))
	for _, in := range d.Inputs {
		if in.Address != "" {
			out = append(out, in.Address)
		}
	}
	return out
}
