package v1

import (
	"fmt"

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
			m := asm.Placeholder.FindStringSubmatch(tok)
			switch {
			case m != nil && asm.ServiceKey(m[1]) == asm.OperatorKey,
				asm.Tweaked(tok, asm.OperatorKey):
				required |= operatorKey
			case m != nil && asm.ServiceKey(m[1]) == asm.BatchCosignerKey:
				required |= batchCosignerKey
			case m != nil && asm.ServiceKey(m[1]) == asm.OperatorExitDelay:
				required |= operatorExitDelay
			case asm.Tweaked(tok, asm.EmulatorKey):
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
