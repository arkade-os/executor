package asm

import "strings"

const (
	OperatorKey      = "OPERATOR_KEY"
	BatchCosignerKey = "BATCH_COSIGNER_KEY"
	SealingKey       = "SEALING_KEY"
	EmulatorKey      = "EMULATOR_KEY"

	OperatorExitDelay = "OPERATOR_EXIT_DELAY"
)

type ReferenceKind uint8

const (
	UnknownReference ReferenceKind = iota
	ServiceValue
	TweakedService
	TweakedField
	ConstructorField
)

// Reference sets Service for a ServiceValue and a TweakedService, Field for a TweakedField and a
// ConstructorField, Function for both tweaked kinds.
type Reference struct {
	Kind                     ReferenceKind
	Service, Field, Function string
}

var keyAliases = map[string]string{
	"SERVER_KEY": OperatorKey, "COSIGNER_KEY": BatchCosignerKey, "ENCRYPTION_KEY": SealingKey,
	"SERVER_EXIT_DELAY": OperatorExitDelay,
}

// ServiceKey returns the service key a placeholder name stands for, so that documents written
// with a former name of a key keep their id and their scripts. Any other name is returned as is.
func ServiceKey(name string) string {
	if key, ok := keyAliases[name]; ok {
		return key
	}
	return name
}

// ParseReference classifies the text between the brackets of a placeholder. A former name of a
// service key stands for it when plain and for nothing when tweaked.
func ParseReference(name string) Reference {
	switch key := ServiceKey(name); key {
	case OperatorKey, BatchCosignerKey, OperatorExitDelay:
		return Reference{Kind: ServiceValue, Service: key}
	}
	parts := strings.Split(name, ":")
	switch {
	case len(parts) == 2 && (parts[0] == OperatorKey || parts[0] == EmulatorKey):
		return Reference{Kind: TweakedService, Service: parts[0], Function: parts[1]}
	case len(parts) == 3 && parts[0] == "TWEAK":
		return Reference{Kind: TweakedField, Field: parts[1], Function: parts[2]}
	case len(parts) == 1:
		return Reference{Kind: ConstructorField, Field: name}
	}
	return Reference{}
}

// TokenReference is ParseReference of a placeholder token and the zero Reference of any other.
func TokenReference(tok string) Reference {
	m := Placeholder.FindStringSubmatch(tok)
	if m == nil {
		return Reference{}
	}
	return ParseReference(m[1])
}
