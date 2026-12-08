package delegation

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	log "github.com/sirupsen/logrus"
)

const streamRetry = time.Second

type active struct {
	stream   delegation.Stream
	trigger  *template.Trigger
	given    map[string][]byte
	emulated bool
}

// RegisterStream has the daemon run a template's trigger against arkd's transactions. The same
// template and variables give the stream already registered; an operator's cancel keeps it
// cancelled.
func (s *Service) RegisterStream(
	ctx context.Context, templateID string, variables map[string]string,
) (*delegation.Stream, error) {
	tmpl, err := s.registry.Usable(ctx, templateID)
	if err != nil {
		return nil, err
	}
	st, err := delegation.NewStream(delegation.StreamParams{
		Template: tmpl, Variables: variables, MinExpiry: s.limits.MinDelegationExpiry,
		Sealing: s.sealing != nil,
	})
	if err != nil {
		return nil, err
	}
	if err := s.streams.AddOrUpdate(ctx, st); err != nil {
		return nil, err
	}
	if st.Status != delegation.StatusActive {
		return nil, delegation.ErrBlocked
	}
	log.WithFields(log.Fields{"id": st.ID, "template": st.TemplateID}).Info("stream registered")
	s.streamsChanged()
	return st, nil
}

func (s *Service) ListStreams(ctx context.Context) ([]delegation.Stream, error) {
	return s.streams.List(ctx, "")
}

func (s *Service) CancelStream(ctx context.Context, id int64) error {
	st, err := s.streams.Get(ctx, id)
	if err != nil {
		return err
	}
	if err := st.Cancel(); err != nil {
		return err
	}
	if err := s.streams.AddOrUpdate(ctx, st); err != nil {
		return err
	}
	log.WithField("id", id).Info("stream cancelled")
	s.streamsChanged()
	return nil
}

func (s *Service) streamsChanged() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

func (s *Service) activeStreams(ctx context.Context) []active {
	streams, err := s.streams.List(ctx, delegation.StatusActive)
	if err != nil {
		log.WithError(err).Error("list streams")
		return nil
	}
	var out []active
	for _, st := range streams {
		tmpl, err := s.registry.Usable(ctx, st.TemplateID)
		if err != nil || len(tmpl.Triggers()) != 1 {
			log.WithError(err).WithField("stream", st.ID).Warn("stream template unusable")
			continue
		}
		given, err := st.Given()
		if err != nil {
			log.WithError(err).WithField("stream", st.ID).Warn("stream variables unusable")
			continue
		}
		out = append(out, active{
			stream: st, trigger: tmpl.Triggers()[0], given: given,
			emulated: tmpl.NamesEmulatorKey(),
		})
	}
	return out
}

// followTransactions reads arkd's transactions while a stream is active; a change of the streams is
// picked up without reopening the subscription.
func (s *Service) followTransactions(ctx context.Context) {
	var txs <-chan string // nil, so never ready, while no stream is active
	stop := func() {}
	unsubscribe := func() { stop(); txs, stop = nil, func() {} }
	defer unsubscribe()
	streams := s.activeStreams(ctx)
	for ctx.Err() == nil {
		if len(streams) > 0 && txs == nil {
			subscribed, cancel, err := s.indexer.Transactions(ctx)
			if err != nil {
				log.WithError(err).Warn("transaction stream")
				s.wait(ctx, streamRetry)
				continue
			}
			txs, stop = subscribed, cancel
		}
		select {
		case <-ctx.Done():
		case <-s.changed:
			if streams = s.activeStreams(ctx); len(streams) == 0 {
				unsubscribe()
			}
		case raw, ok := <-txs:
			if !ok {
				log.Warn("transaction stream ended")
				unsubscribe()
				s.wait(ctx, streamRetry)
				continue
			}
			s.react(ctx, streams, raw)
		}
	}
}

func (s *Service) wait(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// react spawns a delegation for every output of a streamed transaction that a trigger captures and
// its template locks.
func (s *Service) react(ctx context.Context, streams []active, raw string) {
	ptx, err := psbt.NewFromRawBytes(strings.NewReader(raw), true)
	if err != nil {
		log.WithError(err).Debug("streamed transaction is not a psbt")
		return
	}
	for _, st := range streams {
		for _, c := range s.captures(st, ptx) {
			if err := s.spawn(
				ctx, st, ptx.UnsignedTx.TxOut[c.Output].PkScript, c.Variables,
			); err != nil {
				level := log.WarnLevel
				if errors.Is(err, delegation.ErrIneligible) ||
					errors.Is(err, delegation.ErrSignerDeprecated) ||
					errors.Is(err, delegation.ErrInvalidArgs) ||
					errors.Is(err, delegation.ErrBlocked) ||
					ctx.Err() != nil {
					level = log.DebugLevel
				}
				log.WithError(err).
					WithFields(log.Fields{"stream": st.stream.ID, "output": c.Output}).
					Log(level, "no delegation spawned")
			}
		}
	}
}

func (s *Service) captures(st active, ptx *psbt.Packet) []template.Capture {
	var out []template.Capture
	var sealing *btcec.PublicKey
	if s.sealing != nil {
		sealing = s.sealing.PubKey()
	}
	matched := map[int]struct{}{}
	for _, keys := range s.signers.Candidates(st.emulated) {
		captures, err := st.trigger.Match(
			ptx, template.TriggerKeys{Sealing: sealing, Keys: keys}, st.given,
			s.decryptFor(st.stream.TemplateID),
		)
		if err != nil {
			continue
		}
		for _, c := range captures {
			if _, ok := matched[c.Output]; !ok {
				matched[c.Output] = struct{}{}
				out = append(out, c)
			}
		}
	}
	return out
}

func (s *Service) spawn(
	ctx context.Context, st active, output []byte, captured map[string]string,
) error {
	tmpl, err := s.registry.Usable(ctx, st.stream.TemplateID)
	if err != nil {
		return err
	}
	d, err := delegation.Spawn(delegation.SpawnParams{
		Stream: st.stream, Template: tmpl, Output: output, Captured: captured, Now: time.Now(),
		Signers: s.signers, Decrypt: s.decryptFor(st.stream.TemplateID), Network: s.network,
	})
	if err != nil {
		return err
	}
	created, err := s.add(ctx, d, s.limits.MaxStreamChildren)
	if err != nil {
		return err
	}
	log.WithFields(log.Fields{
		"id": created.ID, "stream": st.stream.ID, "addresses": addressesOf(created),
	}).Info("delegation spawned")
	s.notify(*created)
	return nil
}
