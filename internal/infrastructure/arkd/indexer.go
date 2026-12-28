package arkd

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	clientlib "github.com/arkade-os/arkd/pkg/client-lib"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

type TransactionStream interface {
	GetTransactionsStream(ctx context.Context) (<-chan clientlib.TransactionEvent, func(), error)
}

type Indexer struct {
	indexer clientlib.Indexer
	stream  TransactionStream
}

func NewIndexer(indexer clientlib.Indexer, stream TransactionStream) *Indexer {
	return &Indexer{indexer: indexer, stream: stream}
}

func (w *Indexer) Vtxos(
	ctx context.Context, scripts []string, since time.Time,
) ([]ports.Output, error) {
	var out []ports.Output
	for start := 0; start < len(scripts); start += ports.MaxScripts {
		chunk := scripts[start:min(start+ports.MaxScripts, len(scripts))]
		for page := int32(0); ; {
			opts := []clientlib.GetVtxosOption{clientlib.WithScripts(chunk)}
			if !since.IsZero() {
				opts = append(opts, clientlib.WithTimeRange(0, since.UnixMilli()))
			}
			if page > 0 {
				opts = append(opts, clientlib.WithVtxosPage(&clientlib.PageRequest{Index: page}))
			}
			resp, err := w.indexer.GetVtxos(ctx, opts...)
			if err != nil {
				return nil, err
			}
			for _, v := range resp.Vtxos {
				out = append(out, toOutput(v))
			}
			if resp.Page == nil || resp.Page.Next <= resp.Page.Current {
				break
			}
			page = resp.Page.Next
		}
	}
	return out, nil
}

func (w *Indexer) Subscribe(ctx context.Context, scripts []string) (ports.Subscription, error) {
	return subscribe(ctx, w.indexer, scripts)
}

// VirtualTxs matches by txid: the indexer owes no order.
func (w *Indexer) VirtualTxs(ctx context.Context, txids []string) (map[string]*wire.MsgTx, error) {
	resp, err := w.indexer.GetVirtualTxs(ctx, txids)
	if err != nil {
		return nil, fmt.Errorf("get virtual txs: %w", err)
	}
	txs := make(map[string]*wire.MsgTx, len(txids))
	for _, raw := range resp.Txs {
		ptx, err := psbt.NewFromRawBytes(strings.NewReader(raw), true)
		if err != nil {
			return nil, fmt.Errorf("virtual tx: %w", err)
		}
		txs[ptx.UnsignedTx.TxHash().String()] = ptx.UnsignedTx
	}
	for _, txid := range txids {
		if txs[txid] == nil {
			return nil, fmt.Errorf("virtual tx %s not found", txid)
		}
	}
	return txs, nil
}

func (w *Indexer) Transactions(ctx context.Context) (<-chan string, func(), error) {
	events, stop, err := w.stream.GetTransactionsStream(ctx)
	if err != nil {
		return nil, nil, err
	}
	txs := make(chan string, 64)
	go func() {
		defer close(txs)
		for ev := range events {
			if ev.ArkTx == nil {
				continue
			}
			select {
			case txs <- ev.ArkTx.Tx:
			case <-ctx.Done():
				return
			}
		}
	}()
	return txs, stop, nil
}

func toOutput(v clientlib.Vtxo) ports.Output {
	o := ports.Output{
		Outpoint: v.Outpoint.String(), Script: v.Script, Amount: v.Amount, ExpiresAt: v.ExpiresAt,
		CreatedAt: v.CreatedAt, Spent: v.Spent || v.Swept || v.Unrolled, Swept: v.Swept,
	}
	if o.Spent {
		o.SpentBy = cmp.Or(v.SettledBy, v.ArkTxid, v.SpentBy)
	}
	return o
}
