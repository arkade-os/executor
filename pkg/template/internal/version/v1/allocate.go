package v1

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strconv"

	"github.com/arkade-os/executor/pkg/template/internal/asm"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/model"
)

// 21 million bitcoin in satoshis
const maxAmount = 21e14

type allocation struct {
	sats   []uint64
	assets []map[string]uint64
	minted [][]uint64
	fee    uint64
}

type sink struct {
	name   string
	copy   bool
	ctx    int
	routes []assetRoute
}

func (i *Instance) allocate(
	d *draft, sources []*model.Source, fee uint64, dust uint64,
) (*allocation, error) {
	t := i.tmpl
	feeCap := i.feeCap()
	switch {
	case fee > 0 && t.fee == nil:
		return nil, fmt.Errorf(
			"%w: %w: the template pays no fee, asked %d", failure.ErrIneligible,
			failure.ErrUnaffordable, fee,
		)
	case t.fee != nil && fee > feeCap:
		return nil, fmt.Errorf(
			"%w: %w: fee %d exceeds the cap %d", failure.ErrIneligible, failure.ErrUnaffordable,
			fee, feeCap,
		)
	case len(sources) != len(t.inputs):
		return nil, fmt.Errorf(
			"%w: %d sources for %d inputs", failure.ErrIneligible, len(sources), len(t.inputs),
		)
	}
	if k := slices.Index(sources, nil); k >= 0 {
		return nil, fmt.Errorf(
			"%w: input %q has no source", failure.ErrIneligible, t.inputs[k].name,
		)
	}
	a := &allocation{
		sats:   make([]uint64, len(t.outputs)),
		assets: make([]map[string]uint64, len(t.outputs)+len(t.burns)),
		fee:    fee,
	}
	for k := range a.assets {
		a.assets[k] = map[string]uint64{}
	}
	for _, coins := range t.groups {
		name := t.inputs[coins[0]].name
		pool, pooled := uint64(0), map[string]uint64{}
		for _, c := range coins {
			s := sources[c]
			if s.Amount > maxAmount {
				return nil, fmt.Errorf(
					"%w: input %q holds more than 21e14 satoshis", failure.ErrIneligible, name,
				)
			}
			held := map[string]uint64{}
			for _, as := range s.Assets {
				if len(as.ID) != 34 {
					return nil, fmt.Errorf(
						"%w: input %q holds an asset id of %d bytes", failure.ErrIneligible, name,
						len(as.ID),
					)
				}
				if err := credit(held, hex.EncodeToString(as.ID), as.Amount); err != nil {
					return nil, fmt.Errorf("input %q: %w", name, err)
				}
			}
			left, err := i.routeSats(d, c, s.Amount, true, a)
			if err != nil {
				return nil, err
			}
			if err := i.routeAssets(d, c, held, a, true); err != nil {
				return nil, err
			}
			pool += left
			for key, n := range held {
				if err := credit(pooled, key, n); err != nil {
					return nil, fmt.Errorf("input %q: %w", name, err)
				}
			}
		}
		if _, err := i.routeSats(d, coins[0], pool, false, a); err != nil {
			return nil, err
		}
		if err := i.routeAssets(d, coins[0], pooled, a, false); err != nil {
			return nil, err
		}
		for key, n := range pooled {
			if n > 0 {
				return nil, fmt.Errorf(
					"%w: input %q has %d of asset %s without a route", failure.ErrIneligible, name,
					n, key,
				)
			}
		}
	}
	if err := i.mint(d, a); err != nil {
		return nil, err
	}
	if err := i.checkDust(a, dust); err != nil {
		return nil, err
	}
	return a, nil
}

func (i *Instance) routeSats(
	d *draft, slot int, amount uint64, copies bool, a *allocation,
) (uint64, error) {
	t := i.tmpl
	left := amount
	mine := func(o output, dr draw) bool { return dr.from == slot && (o.coin >= 0) == copies }
	for k, o := range t.outputs {
		for _, dr := range o.draws {
			if !mine(o, dr) || dr.amount == nil {
				continue
			}
			n, err := i.fixedAmount(dr.amount, d, o.from)
			if err != nil {
				return 0, fmt.Errorf("output %q: %w", o.name, err)
			}
			if n > left {
				return 0, fmt.Errorf(
					"%w: output %q draws %d of %d left", failure.ErrIneligible, o.name, n, left,
				)
			}
			left -= n
			a.sats[k] += n
		}
	}
	if !copies && t.fee != nil && t.fee.from == slot {
		if a.fee > left {
			return 0, fmt.Errorf(
				"%w: %w: input %q cannot pay fee %d", failure.ErrIneligible,
				failure.ErrUnaffordable, t.inputs[t.fee.from].name, a.fee,
			)
		}
		left -= a.fee
	}
	for k, o := range t.outputs {
		for _, dr := range o.draws {
			if mine(o, dr) && dr.amount == nil {
				a.sats[k] += left
				left = 0
			}
		}
	}
	return left, nil
}

func (i *Instance) routeAssets(
	d *draft, slot int, held map[string]uint64, a *allocation, copies bool,
) error {
	named := map[string]bool{}
	sinks := i.tmpl.sinks()
	for pass := range 3 {
		for k, o := range sinks {
			for _, r := range o.routes {
				if r.from != slot || o.copy != copies || pass != routePass(r) {
					continue
				}
				var key string
				if r.asset != nil {
					id, err := i.decoded(r.asset, "asset", d, o.ctx)
					if err != nil {
						return fmt.Errorf("%s asset: %w", o.name, err)
					}
					key = hex.EncodeToString(id)
				}
				var err error
				switch pass {
				case 0:
					var n uint64
					if n, err = i.fixedAmount(r.amount, d, o.ctx); err != nil {
						return fmt.Errorf("%s asset %s: %w", o.name, key, err)
					}
					if n > held[key] {
						return fmt.Errorf(
							"%w: %s draws %d of asset %s, input %q holds %d", failure.ErrIneligible,
							o.name, n, key, i.tmpl.inputs[slot].name, held[key],
						)
					}
					held[key] -= n
					err = credit(a.assets[k], key, n)
				case 1:
					if named[key] {
						return fmt.Errorf(
							"%w: input %q has two remainder routes for asset %s",
							failure.ErrIneligible, i.tmpl.inputs[slot].name, key,
						)
					}
					named[key] = true
					err = credit(a.assets[k], key, held[key])
					delete(held, key)
				case 2:
					for key, n := range held {
						if err = credit(a.assets[k], key, n); err != nil {
							break
						}
					}
					clear(held)
				}
				if err != nil {
					return fmt.Errorf("%s: %w", o.name, err)
				}
			}
		}
	}
	return nil
}

func (i *Instance) mint(d *draft, a *allocation) error {
	t := i.tmpl
	a.minted = make([][]uint64, len(t.issues))
	for j := range a.minted {
		a.minted[j] = make([]uint64, len(t.outputs))
	}
	for k, o := range t.outputs {
		for _, r := range o.assets {
			if r.issue < 0 {
				continue
			}
			is := t.issues[r.issue]
			n, err := i.fixedAmount(r.amount, d, o.from)
			if err != nil {
				return fmt.Errorf("output %q issue %q: %w", o.name, is.name, err)
			}
			if is.asset == nil {
				sum, carry := bits.Add64(a.minted[r.issue][k], n, 0)
				if carry != 0 {
					return fmt.Errorf("%w: issue %q overflows", failure.ErrIneligible, is.name)
				}
				a.minted[r.issue][k] = sum
				continue
			}
			id, err := i.decoded(is.asset, "asset", d, o.from)
			if err != nil {
				return fmt.Errorf("issue %q asset: %w", is.name, err)
			}
			if err := credit(a.assets[k], hex.EncodeToString(id), n); err != nil {
				return fmt.Errorf("output %q: %w", o.name, err)
			}
		}
	}
	return nil
}

func (i *Instance) checkDust(a *allocation, dust uint64) error {
	for k, o := range i.tmpl.outputs {
		if a.sats[k] < dust {
			return fmt.Errorf(
				"%w: %w: output %q holds %d, minimum %d", failure.ErrIneligible,
				failure.ErrUnaffordable, o.name, a.sats[k], dust,
			)
		}
	}
	return nil
}

func (i *Instance) fixedAmount(b byteTemplate, d *draft, slot int) (uint64, error) {
	raw, err := i.resolve(b, d, slot)
	if err != nil {
		if !errors.Is(err, failure.ErrIneligible) {
			err = fmt.Errorf("%w: %w", failure.ErrIneligible, err)
		}
		return 0, err
	}
	n, err := asm.ParseScriptNum(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf(
			"%w: amount of %d bytes is not a positive number", failure.ErrIneligible, len(raw),
		)
	}
	return uint64(n), nil
}

func (t *Template) sinks() []sink {
	out := make([]sink, 0, len(t.outputs)+len(t.burns))
	for _, o := range t.outputs {
		out = append(out, sink{
			name:   "output " + strconv.Quote(o.name),
			copy:   o.coin >= 0,
			ctx:    o.from,
			routes: o.assets,
		})
	}
	for _, b := range t.burns {
		out = append(out, sink{name: "a burn", ctx: b.from, routes: []assetRoute{b}})
	}
	return out
}

func credit(m map[string]uint64, key string, n uint64) error {
	if n == 0 {
		return nil
	}
	sum, carry := bits.Add64(m[key], n, 0)
	if carry != 0 {
		return fmt.Errorf("%w: asset %s overflows", failure.ErrIneligible, key)
	}
	m[key] = sum
	return nil
}

func routePass(r assetRoute) int {
	switch {
	case r.amount != nil:
		return 0
	case r.asset != nil:
		return 1
	}
	return 2
}
