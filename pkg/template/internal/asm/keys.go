package asm

import "strings"

const (
	OperatorKey      = "OPERATOR_KEY"
	BatchCosignerKey = "BATCH_COSIGNER_KEY"
	SealingKey       = "SEALING_KEY"
	EmulatorKey      = "EMULATOR_KEY"

	OperatorExitDelay = "OPERATOR_EXIT_DELAY"
)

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

// Tweaked is whether tok is the placeholder of key tweaked by an arkade script, <key:fn>.
func Tweaked(tok, key string) bool {
	_, ok := TweakedBy(tok, key)
	return ok
}

// TweakedBy returns the function whose arkade script tweaks key in the placeholder <key:fn>.
func TweakedBy(tok, key string) (fn string, ok bool) {
	rest, opened := strings.CutPrefix(tok, "<"+key+":")
	fn, closed := strings.CutSuffix(rest, ">")
	if !opened || !closed {
		return "", false
	}
	return fn, true
}
