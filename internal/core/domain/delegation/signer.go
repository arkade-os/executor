package delegation

import (
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/btcsuite/btcd/btcec/v2"
)

// Signer is a key arkd's signer rotated away from and still signs with. A zero Cutoff never
// passes.
type Signer struct {
	Pubkey *btcec.PublicKey
	Cutoff time.Time
}

// Signers are the keys the contracts of a delegation may be built on.
type Signers struct {
	Operator      *btcec.PublicKey // arkd's current signer key
	Deprecated    []Signer
	BatchCosigner *btcec.PublicKey
	ExitDelay     arklib.RelativeLocktime
}

// Current is the key set of a new contract: arkd's current signer key is the operator, and no key
// is the emulator's.
func (s Signers) Current() template.Keys {
	return template.Keys{
		Operator: s.Operator, BatchCosigner: s.BatchCosigner, ExitDelay: s.ExitDelay,
	}
}

// Candidates lists every key set a contract may be built on, the current keys first: a deprecated
// key of arkd's signer stands for the operator and, when emulated, for the emulator, whose key
// arkd's signer took over. The first set that locks a script names a deprecated key only where the
// script needs it.
func (s Signers) Candidates(emulated bool) []template.Keys {
	operators := []*btcec.PublicKey{s.Operator}
	var emulators []*btcec.PublicKey
	for _, d := range s.Deprecated {
		operators = appendKey(operators, d.Pubkey)
		if emulated {
			emulators = appendKey(emulators, d.Pubkey)
		}
	}
	if len(emulators) == 0 {
		emulators = []*btcec.PublicKey{nil}
	}
	out := make([]template.Keys, 0, len(operators)*len(emulators))
	for _, operator := range operators {
		for _, emulator := range emulators {
			out = append(out, template.Keys{
				Operator: operator, Emulator: emulator, BatchCosigner: s.BatchCosigner,
				ExitDelay: s.ExitDelay,
			})
		}
	}
	return out
}

// Accepts reports whether arkd cosigns a spend of typ under keys at now. arkd refuses a deprecated
// key past its cutoff in a batch and offchain, and cosigns an onchain transaction whatever the
// cutoff.
func (s Signers) Accepts(keys template.Keys, typ template.Type, now time.Time) bool {
	if typ == template.Onchain {
		return true
	}
	for _, d := range s.Deprecated {
		named := sameKey(d.Pubkey, keys.Operator) || sameKey(d.Pubkey, keys.Emulator)
		if named && !d.Cutoff.IsZero() && now.After(d.Cutoff) {
			return false
		}
	}
	return true
}

func appendKey(keys []*btcec.PublicKey, key *btcec.PublicKey) []*btcec.PublicKey {
	if key == nil {
		return keys
	}
	for _, k := range keys {
		if sameKey(k, key) {
			return keys
		}
	}
	return append(keys, key)
}

func sameKey(a, b *btcec.PublicKey) bool {
	return a != nil && b != nil && a.IsEqual(b)
}
