package arkd

import (
	"context"
	"strings"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/arkd/pkg/ark-lib/tree"
	clientlib "github.com/arkade-os/arkd/pkg/client-lib"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/btcsuite/btcd/psbt/v2"
	log "github.com/sirupsen/logrus"
)

const (
	// blockDelayLimit is the first delay arkd gives in seconds rather than blocks.
	blockDelayLimit = 512

	reopenMin = time.Second
	reopenMax = 30 * time.Second
)

type trees struct {
	intents                 *intents
	batch                   string
	ours                    []intent
	vtxoTree, connectorTree []tree.TxTreeNode
	connectors              map[string]*psbt.Packet
}

func (c *Client) BatchEvents(ctx context.Context) (<-chan ports.BatchEvent, func(), error) {
	ctx, cancel := context.WithCancel(ctx)
	events, stop, err := c.ark.GetEventStream(ctx, nil)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	out := make(chan ports.BatchEvent, 64)
	go func() {
		defer close(out)
		delay := reopenMin
		for {
			opened := time.Now()
			ended := c.forward(ctx, events, out)
			stop()
			if !ended || !emit(ctx, out, ports.StreamLost{}) {
				return
			}
			log.Error("batch event stream ended")
			if time.Since(opened) > reopenMax {
				delay = reopenMin
			}
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				delay = min(2*delay, reopenMax)
				if events, stop, err = c.ark.GetEventStream(ctx, nil); err == nil {
					break
				}
				log.WithError(err).Warn("reopen the batch event stream")
			}
			if !emit(ctx, out, ports.StreamReconnected{}) {
				stop()
				return
			}
		}
	}()
	return out, cancel, nil
}

func (c *Client) UpdateTopics(ctx context.Context, add, remove []string) error {
	_, _, _, err := c.ark.ModifyStreamTopics(ctx, add, remove)
	return err
}

func (c *Client) forward(
	ctx context.Context, events <-chan clientlib.BatchEventChannel, out chan<- ports.BatchEvent,
) bool {
	r := trees{intents: &c.intents}
	for {
		select {
		case <-ctx.Done():
			return false
		case ev, ok := <-events:
			if !ok {
				return true
			}
			if converted := r.convert(ev); converted != nil && !emit(ctx, out, converted) {
				return false
			}
		}
	}
}

func (r *trees) convert(ev clientlib.BatchEventChannel) ports.BatchEvent {
	if ev.Err != nil {
		log.WithError(ev.Err).Warn("batch event stream")
		return nil
	}
	if ev.Connection != nil {
		switch ev.Connection.State {
		case clientlib.StreamConnectionStateDisconnected:
			return ports.StreamLost{}
		case clientlib.StreamConnectionStateReconnected:
			return ports.StreamReconnected{}
		}
		return nil
	}
	switch e := ev.Event.(type) {
	case clientlib.BatchStartedEvent:
		r.vtxoTree, r.connectorTree, r.connectors = nil, nil, nil
		r.intents.settle(time.Second)
		r.batch, r.ours = e.Id, r.intents.selected(e.HashedIntentIds)
		return ports.BatchStarted{
			ID: e.Id, Selected: proofTxids(r.ours), BatchExpiry: relativeLocktime(e.BatchExpiry),
		}
	case clientlib.TreeTxEvent:
		if e.BatchIndex == 0 {
			r.vtxoTree = append(r.vtxoTree, e.Node)
		} else {
			r.connectorTree = append(r.connectorTree, e.Node)
			if len(e.Node.Children) == 0 {
				r.assign(e)
			}
		}
	case clientlib.TreeSigningStartedEvent:
		if len(r.vtxoTree) == 0 {
			return nil
		}
		vtxoTree, err := tree.NewTxTree(r.vtxoTree)
		if err != nil {
			log.WithError(err).WithField("batch", e.Id).Warn("vtxo tree of a batch")
			return nil
		}
		return ports.TreeSigningStarted{
			ID: e.Id, UnsignedCommitmentTx: e.UnsignedCommitmentTx,
			CosignersPubkeys: e.CosignersPubkeys, VtxoTree: vtxoTree,
		}
	case clientlib.TreeNoncesAggregatedEvent:
		return ports.TreeNoncesAggregated{ID: e.Id, TreeNonces: e.Nonces}
	case clientlib.BatchFinalizationEvent:
		var connectors *tree.TxTree
		if len(r.connectorTree) > 0 {
			var err error
			if connectors, err = tree.NewTxTree(r.connectorTree); err != nil {
				log.WithError(err).WithField("batch", e.Id).Warn("connector tree of a batch")
				return nil
			}
		}
		return ports.BatchFinalization{
			ID: e.Id, CommitmentTx: e.Tx, ConnectorTree: connectors, Connectors: r.connectors,
		}
	case clientlib.BatchFinalizedEvent:
		r.end(e.Id)
		return ports.BatchFinalized{ID: e.Id, CommitmentTxid: e.Txid}
	case clientlib.BatchFailedEvent:
		var blame []string
		if e.Id == r.batch {
			blame = blamed(e.Reason, r.ours)
		}
		r.end(e.Id)
		return ports.BatchFailed{ID: e.Id, Reason: e.Reason, Blamed: blame}
	}
	return nil
}

func (r *trees) assign(e clientlib.TreeTxEvent) {
	leaf, err := psbt.NewFromRawBytes(strings.NewReader(e.Node.Tx), true)
	if err != nil {
		log.WithError(err).WithField("batch", e.Id).Warn("connector of a batch")
		return
	}
	if r.connectors == nil {
		r.connectors = map[string]*psbt.Packet{}
	}
	for _, coin := range e.Topic {
		r.connectors[coin] = leaf
	}
}

func (r *trees) end(batch string) {
	if batch == r.batch {
		r.intents.forget(r.ours)
		r.ours = nil
	}
}

func emit(ctx context.Context, out chan<- ports.BatchEvent, ev ports.BatchEvent) bool {
	select {
	case out <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

func relativeLocktime(delay int64) arklib.RelativeLocktime {
	if delay >= blockDelayLimit {
		return arklib.RelativeLocktime{Type: arklib.LocktimeTypeSecond, Value: uint32(delay)}
	}
	return arklib.RelativeLocktime{Type: arklib.LocktimeTypeBlock, Value: uint32(delay)}
}
