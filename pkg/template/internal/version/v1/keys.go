package v1

import (
	"fmt"
	"slices"

	"github.com/arkade-os/executor/pkg/template/artifact"
	"github.com/arkade-os/executor/pkg/template/internal/asm"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/model"
)

type keyRequirements uint8

const (
	operatorKey keyRequirements = 1 << iota
	emulatorKey
	batchCosignerKey
	operatorExitDelay
)

const maxArkadeTweaks = 16

func (i *Instance) OfflineSpend(directOnchain bool) error {
	var arkdTweaked, emulatorTweaked bool
	for _, in := range i.tmpl.inputs {
		leaf := in.leaf
		if leaf == nil {
			return fmt.Errorf("%w: input %q has no spend leaf", failure.ErrUnsupported, in.name)
		}
		for _, w := range leaf.Witness {
			if w.Type == "signature" && !w.Injected {
				return fmt.Errorf(
					"%w: input %q: leaf %q needs signature %q, which nobody injects",
					failure.ErrUnsupported, in.name, leaf.Name, w.Name,
				)
			}
		}
		arkd, emulator, err := offlineSigners(leaf.Asm, directOnchain)
		if err != nil {
			return fmt.Errorf("%w: input %q: %v", failure.ErrUnsupported, in.name, err)
		}
		arkdTweaked, emulatorTweaked = arkdTweaked || arkd, emulatorTweaked || emulator
	}
	if arkdTweaked && emulatorTweaked {
		return fmt.Errorf(
			"%w: the spent leaves name both arkd's tweaked key and the emulator's",
			failure.ErrUnsupported,
		)
	}
	return nil
}

func (t *Template) checkKeys(keys model.Keys) error {
	switch {
	case t.requiredKeys&operatorKey != 0 && keys.Operator == nil:
		return fmt.Errorf("%w: missing operator key", failure.ErrUnsupported)
	case t.requiredKeys&emulatorKey != 0 && keys.Emulator == nil:
		return fmt.Errorf("%w: missing emulator key", failure.ErrUnsupported)
	case t.requiredKeys&batchCosignerKey != 0 && keys.BatchCosigner == nil:
		return fmt.Errorf("%w: missing batch cosigner key", failure.ErrUnsupported)
	case t.requiredKeys&operatorExitDelay != 0 && keys.ExitDelay.Value == 0:
		return fmt.Errorf("%w: missing operator exit delay", failure.ErrUnsupported)
	}
	return nil
}

// keysRequired records service placeholders while compiling. Construction builds
// the entire contract tree, including unselected leaves.
func keysRequired(def *artifact.Definition) keyRequirements {
	var required keyRequirements
	tokens := func(script []string) {
		for _, tok := range script {
			switch asm.TokenReference(tok).Service {
			case asm.OperatorKey:
				required |= operatorKey
			case asm.BatchCosignerKey:
				required |= batchCosignerKey
			case asm.OperatorExitDelay:
				required |= operatorExitDelay
			case asm.EmulatorKey:
				required |= emulatorKey
			}
		}
	}
	for _, fn := range def.Functions {
		if fn.Arkade != nil {
			tokens(fn.Arkade.Asm)
		}
		for _, leaf := range fn.Leaves {
			tokens(leaf.Asm)
		}
	}
	return required
}

// arkd settles a leaf only when it names its signer key, plain or tweaked by an arkade script, and
// its plain key signs no bitcoin transaction.
func offlineSigners(
	tokens []string, directOnchain bool,
) (arkdTweaked, emulatorTweaked bool, err error) {
	arkdPlain := false
	for n, tok := range tokens {
		switch tok {
		case "OP_CHECKSIG", "OP_CHECKSIGVERIFY", "OP_CHECKSIGADD":
		default:
			continue
		}
		if n == 0 {
			return false, false, fmt.Errorf("%w: checksig has no key", failure.ErrUnsupported)
		}
		key := tokens[n-1]
		ref := asm.TokenReference(key)
		switch {
		case ref.Kind == asm.TweakedService && ref.Service == asm.EmulatorKey:
			emulatorTweaked = true
		case ref.Kind == asm.TweakedService && ref.Service == asm.OperatorKey:
			arkdTweaked = true
		case ref.Kind == asm.ServiceValue && ref.Service == asm.OperatorKey && !directOnchain:
			arkdPlain = true
		default:
			return false, false, fmt.Errorf(
				"%w: signer %s is not available offline", failure.ErrUnsupported, key,
			)
		}
	}
	if !directOnchain && !arkdPlain && !arkdTweaked {
		return false, false, fmt.Errorf("%w: arkd signs no key of the leaf", failure.ErrUnsupported)
	}
	return arkdTweaked, emulatorTweaked, nil
}

func unspentCovenants(def *artifact.Definition, spent string) []string {
	var names []string
	for _, f := range def.Functions {
		for _, l := range f.Leaves {
			for _, tok := range l.Asm {
				ref := asm.TokenReference(tok)
				if ref.Kind == asm.TweakedService && ref.Service == asm.OperatorKey &&
					ref.Function != spent && !slices.Contains(names, ref.Function) {
					names = append(names, ref.Function)
				}
			}
		}
	}
	slices.Sort(names)
	return names
}
