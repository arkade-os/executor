package v1

import (
	"bytes"
	"fmt"
	"slices"

	"github.com/arkade-os/executor/pkg/template/internal/model"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/executor/pkg/template/internal/contract"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
)

// Instance is a template bound to keys, variables and, unless it is a watch, sources.
type Instance struct {
	base      *Template // before expansion
	watch     bool
	tmpl      *Template
	keys      model.Keys
	vars      map[string][]byte
	contracts []*contract.Contract       // per slot
	locktimes []*arklib.AbsoluteLocktime // per slot, nil without a CLTV spend leaf
	locktime  uint32                     // the transaction's nLockTime
	sequences []uint32                   // per slot
}

func (t *Template) Instantiate(c model.Context) (*Instance, error) {
	if err := t.checkKeys(c.Keys); err != nil {
		return nil, err
	}
	vars, err := t.open(c.Variables, c.Decrypt)
	if err != nil {
		return nil, err
	}
	if err := t.validateVariables(vars, false); err != nil {
		return nil, err
	}
	watch := c.Sources == nil
	sources := c.Sources
	coins := c.Coins
	if watch {
		coins = nil
	}
	x, err := t.expand(coins)
	if err != nil {
		return nil, err
	}
	if watch {
		if !t.ContextFree() {
			return nil, fmt.Errorf(
				"%w: a watch needs context-free contract arguments", failure.ErrUnsupported,
			)
		}
		sources = make([]*model.Source, len(x.inputs))
		for slot := range sources {
			sources[slot] = &model.Source{}
		}
	} else if err := checkSources(sources, len(x.inputs)); err != nil {
		return nil, err
	}
	d := newDraft(t.typ, sources)
	d.contextFree = watch

	i := &Instance{base: t, watch: watch, tmpl: x, keys: c.Keys, vars: map[string][]byte{}}
	var csvs []*uint32
	for n, v := range vars {
		i.vars[n] = bytes.Clone(v)
	}
	for slot, in := range x.inputs {
		ct, err := i.contractOf(&in.contract, d, slot, watch)
		if err != nil {
			return nil, fmt.Errorf("input %q: %w", in.name, err)
		}
		if err := checkClosure(in, ct, t.typ); err != nil {
			return nil, err
		}
		cltv, csv := leafLocks(in.proof(ct).Script)
		var lt *arklib.AbsoluteLocktime
		if cltv != nil {
			v := arklib.AbsoluteLocktime(*cltv)
			lt = &v
		}
		i.locktimes = append(i.locktimes, lt)
		csvs = append(csvs, csv)
		if !watch {
			if err := checkSourceScript(in, sources[slot], ct); err != nil {
				return nil, err
			}
		}
		i.contracts = append(i.contracts, ct)
	}
	if !sameDomain(i.locktimes) {
		return nil, fmt.Errorf(
			"%w: locktimes mix block heights and timestamps",
			failure.ErrUnsupported,
		)
	}
	if err := i.resolveLocks(csvs); err != nil {
		return nil, err
	}
	return i, nil
}

func (i *Instance) Tapscripts(slot int) []string {
	return slices.Clone(i.contracts[i.firstCoin(slot)].Tapscripts)
}

func (i *Instance) PkScript(slot int) []byte {
	return bytes.Clone(i.contracts[i.firstCoin(slot)].PkScript)
}

func checkSources(sources []*model.Source, n int) error {
	if len(sources) != n {
		return fmt.Errorf("%w: %d sources for %d inputs", failure.ErrIneligible, len(sources), n)
	}
	for i, s := range sources {
		if s == nil || s.Tx == nil {
			return fmt.Errorf("%w: source %d or its transaction missing", failure.ErrIneligible, i)
		}
		for _, in := range s.Tx.TxIn {
			if in == nil {
				return fmt.Errorf(
					"%w: source %d has a nil transaction input",
					failure.ErrIneligible,
					i,
				)
			}
		}
		for _, out := range s.Tx.TxOut {
			if out == nil {
				return fmt.Errorf(
					"%w: source %d has a nil transaction output",
					failure.ErrIneligible,
					i,
				)
			}
		}
		if !isBound(s) {
			return fmt.Errorf(
				"%w: source %d is not the output of its transaction", failure.ErrIneligible, i,
			)
		}
		if slices.ContainsFunc(
			sources[:i], func(o *model.Source) bool { return o.Outpoint == s.Outpoint },
		) {
			return fmt.Errorf("%w: source %d repeats an outpoint", failure.ErrIneligible, i)
		}
	}
	return nil
}
