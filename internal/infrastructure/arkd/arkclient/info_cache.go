package arkclient

import (
	"context"
	"maps"
	"slices"
	"time"

	clientlib "github.com/arkade-os/arkd/pkg/client-lib"
)

const infoMaxAge = 24 * time.Hour

type Client interface {
	clientlib.Client
	GetCachedInfo(ctx context.Context) (*clientlib.Info, error)
	SubmitOnchainTx(ctx context.Context, tx string) (txid string, err error)
}

func (c *grpcClient) GetCachedInfo(ctx context.Context) (*clientlib.Info, error) {
	if info := c.getInfo(); info != nil {
		return info, nil
	}
	return c.GetInfo(ctx)
}

func (c *grpcClient) getInfo() *clientlib.Info {
	c.infoMu.RLock()
	defer c.infoMu.RUnlock()

	if c.info == nil || time.Since(c.infoFetchedAt) > infoMaxAge {
		return nil
	}
	return copyInfo(*c.info)
}

func (c *grpcClient) setInfo(info clientlib.Info) {
	c.infoMu.Lock()
	defer c.infoMu.Unlock()

	c.info = copyInfo(info)
	c.infoFetchedAt = time.Now()
}

func refreshOnDigestMismatch[T any](
	a *grpcClient, ctx context.Context, call func() (T, error),
) (T, error) {
	res, err := call()
	if isDigestMismatch(err) {
		_, _ = a.GetInfo(ctx)
	}
	return res, err
}

func copyInfo(info clientlib.Info) *clientlib.Info {
	info.DeprecatedSignerPubKeys = slices.Clone(info.DeprecatedSignerPubKeys)
	info.ServiceStatus = maps.Clone(info.ServiceStatus)
	return &info
}
