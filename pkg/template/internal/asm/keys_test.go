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

func TestParseReference(t *testing.T) {
	for _, f := range []struct {
		name, given string
		want        Reference
	}{
		{"operator key", "OPERATOR_KEY", Reference{Kind: ServiceValue, Service: OperatorKey}},
		{"former operator name", "SERVER_KEY", Reference{Kind: ServiceValue, Service: OperatorKey}},
		{
			"batch cosigner key", "BATCH_COSIGNER_KEY",
			Reference{Kind: ServiceValue, Service: BatchCosignerKey},
		},
		{
			"former batch cosigner name", "COSIGNER_KEY",
			Reference{Kind: ServiceValue, Service: BatchCosignerKey},
		},
		{
			"operator exit delay", "OPERATOR_EXIT_DELAY",
			Reference{Kind: ServiceValue, Service: OperatorExitDelay},
		},
		{
			"former operator exit delay name", "SERVER_EXIT_DELAY",
			Reference{Kind: ServiceValue, Service: OperatorExitDelay},
		},
		{
			"operator key tweaked", "OPERATOR_KEY:renew",
			Reference{Kind: TweakedService, Service: OperatorKey, Function: "renew"},
		},
		{
			"emulator key tweaked", "EMULATOR_KEY:claim",
			Reference{Kind: TweakedService, Service: EmulatorKey, Function: "claim"},
		},
		{
			"no function", "OPERATOR_KEY:",
			Reference{Kind: TweakedService, Service: OperatorKey},
		},
		{"former name tweaked", "SERVER_KEY:renew", Reference{}},
		{"two functions", "OPERATOR_KEY:renew:claim", Reference{}},
		{
			"field tweaked", "TWEAK:owner:claim",
			Reference{Kind: TweakedField, Field: "owner", Function: "claim"},
		},
		{"tweak without function", "TWEAK:owner", Reference{}},
		{"field", "owner", Reference{Kind: ConstructorField, Field: "owner"}},
		{
			"plain emulator key", "EMULATOR_KEY",
			Reference{Kind: ConstructorField, Field: EmulatorKey},
		},
		{"sealing key", "SEALING_KEY", Reference{Kind: ConstructorField, Field: SealingKey}},
		{
			"former sealing name", "ENCRYPTION_KEY",
			Reference{Kind: ConstructorField, Field: "ENCRYPTION_KEY"},
		},
		{"two parts", "owner:claim", Reference{}},
	} {
		t.Run(f.name, func(t *testing.T) {
			require.Equal(t, f.want, ParseReference(f.given))
		})
	}
}

func TestTokenReference(t *testing.T) {
	for _, f := range []struct {
		name, tok string
		want      Reference
	}{
		{
			"operator key tweaked", "<OPERATOR_KEY:renew>",
			Reference{Kind: TweakedService, Service: OperatorKey, Function: "renew"},
		},
		{
			"emulator key tweaked", "<EMULATOR_KEY:claim>",
			Reference{Kind: TweakedService, Service: EmulatorKey, Function: "claim"},
		},
		{
			"no function", "<OPERATOR_KEY:>",
			Reference{Kind: TweakedService, Service: OperatorKey},
		},
		{
			"another key", "<EMULATOR_KEY:renew>",
			Reference{Kind: TweakedService, Service: EmulatorKey, Function: "renew"},
		},
		{"plain key", "<OPERATOR_KEY>", Reference{Kind: ServiceValue, Service: OperatorKey}},
		{"former name", "<SERVER_KEY:renew>", Reference{}},
		{"unclosed", "<OPERATOR_KEY:renew", Reference{}},
		{"not a placeholder", "OPERATOR_KEY:renew", Reference{}},
		{"nested brackets", "<OPERATOR_KEY:<renew>>", Reference{}},
	} {
		t.Run(f.name, func(t *testing.T) {
			require.Equal(t, f.want, TokenReference(f.tok))
		})
	}
}
