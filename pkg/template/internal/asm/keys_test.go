package asm

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServiceKey(t *testing.T) {
	for _, f := range []struct {
		name, given, want string
	}{
		{"operator", "OPERATOR_KEY", OperatorKey},
		{"former operator name", "SERVER_KEY", OperatorKey},
		{"batch cosigner", "BATCH_COSIGNER_KEY", BatchCosignerKey},
		{"former batch cosigner name", "COSIGNER_KEY", BatchCosignerKey},
		{"sealing", "SEALING_KEY", SealingKey},
		{"former sealing name", "ENCRYPTION_KEY", SealingKey},
		{"emulator", "EMULATOR_KEY", EmulatorKey},
		{"operator exit delay", "OPERATOR_EXIT_DELAY", OperatorExitDelay},
		{"former operator exit delay name", "SERVER_EXIT_DELAY", OperatorExitDelay},
		{"variable", "owner", "owner"},
		{"lower case former name", "server_key", "server_key"},
	} {
		t.Run(f.name, func(t *testing.T) {
			require.Equal(t, f.want, ServiceKey(f.given))
		})
	}
}

func TestTweakedBy(t *testing.T) {
	for _, f := range []struct {
		name, tok, key, want string
		ok                   bool
	}{
		{"operator key tweaked", "<OPERATOR_KEY:renew>", OperatorKey, "renew", true},
		{"emulator key tweaked", "<EMULATOR_KEY:claim>", EmulatorKey, "claim", true},
		{"no function", "<OPERATOR_KEY:>", OperatorKey, "", true},
		{"another key", "<EMULATOR_KEY:renew>", OperatorKey, "", false},
		{"plain key", "<OPERATOR_KEY>", OperatorKey, "", false},
		{"former name", "<SERVER_KEY:renew>", OperatorKey, "", false},
		{"unclosed", "<OPERATOR_KEY:renew", OperatorKey, "", false},
		{"not a placeholder", "OPERATOR_KEY:renew", OperatorKey, "", false},
	} {
		t.Run(f.name, func(t *testing.T) {
			fn, ok := TweakedBy(f.tok, f.key)
			require.Equal(t, f.ok, ok)
			require.Equal(t, f.want, fn)
		})
	}
}
