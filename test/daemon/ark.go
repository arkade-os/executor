package daemon

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/arkd/pkg/ark-lib/arkfee"
	"github.com/arkade-os/arkd/pkg/ark-lib/script"
	clientlib "github.com/arkade-os/arkd/pkg/client-lib"
	domain "github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/internal/core/ports"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type ark struct {
	clientlib.Indexer

	mu           sync.Mutex
	operator     *btcec.PrivateKey
	deprecated   []deprecatedKey
	vtxos        map[string]clientlib.Vtxo
	txs          map[string]string
	subs         map[string]*subscription
	txStreams    map[int]chan clientlib.TransactionEvent
	vtxosDelay   time.Duration
	sinceRestart arkCalls
	refuse       error
	hangSubmit   bool
	hangFinalize bool
	unreachable  bool
	intentFee    string
	boardingFee  string
	chain        *chain
	sessions     sessions
	once         sync.Once
}

var retiredEmulator = newKey(3)

type arkCalls struct {
	subscriptionSizes, vtxosChunks []int
	vtxosAfter                     []int64
	submitted, finalized, cosigned []string
}

type deprecatedKey struct {
	key    *btcec.PrivateKey
	cutoff time.Time
}

func newArk(chain *chain) *ark {
	return &ark{
		operator: newKey(1), deprecated: []deprecatedKey{{key: retiredEmulator}},
		vtxos: map[string]clientlib.Vtxo{}, txs: map[string]string{},
		subs: map[string]*subscription{}, txStreams: map[int]chan clientlib.TransactionEvent{},
		chain: chain, sessions: newSessions(),
	}
}

func (a *ark) FreshInfo(ctx context.Context) (ports.ArkInfo, error) { return a.Info(ctx) }

func (a *ark) Info(context.Context) (ports.ArkInfo, error) {
	a.mu.Lock()
	down, operator := a.unreachable, a.operator.PubKey()
	a.mu.Unlock()
	if down {
		return ports.ArkInfo{}, status.Error(codes.Unavailable, "connection refused")
	}
	unroll, err := (&script.CSVMultisigClosure{
		MultisigClosure: script.MultisigClosure{PubKeys: []*btcec.PublicKey{operator}},
		Locktime:        arklib.RelativeLocktime{Type: arklib.LocktimeTypeBlock, Value: 144},
	}).Script()
	if err != nil {
		return ports.ArkInfo{}, err
	}
	forfeitScript, err := txscript.PayToTaprootScript(forfeitKey.PubKey())
	if err != nil {
		return ports.ArkInfo{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	deprecated := make([]domain.Signer, len(a.deprecated))
	for i, d := range a.deprecated {
		deprecated[i] = domain.Signer{Pubkey: d.key.PubKey(), Cutoff: d.cutoff}
	}
	return ports.ArkInfo{
		Network: arklib.BitcoinRegTest, SignerPubkey: operator, DeprecatedSigners: deprecated,
		ForfeitPubkey: forfeitKey.PubKey(), ForfeitOutputScript: forfeitScript, Dust: 330,
		CheckpointTapscript: unroll,
		UnilateralExitDelay: arklib.RelativeLocktime{Type: arklib.LocktimeTypeBlock, Value: 144},
		SessionDuration:     a.sessions.duration,
		IntentFees: arkfee.Config{
			IntentOffchainInputProgram: a.intentFee, IntentOnchainInputProgram: a.boardingFee,
		},
	}, nil
}

// Deprecate has the signer keep signing with key, which arkd refuses past a non-zero cutoff.
func (a *ark) Deprecate(key *btcec.PrivateKey, cutoff time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deprecated = slices.DeleteFunc(a.deprecated, func(d deprecatedKey) bool {
		return d.key.PubKey().IsEqual(key.PubKey())
	})
	a.deprecated = append(a.deprecated, deprecatedKey{key: key, cutoff: cutoff})
}

func (a *ark) Forget(key *btcec.PrivateKey) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deprecated = slices.DeleteFunc(a.deprecated, func(d deprecatedKey) bool {
		return d.key.PubKey().IsEqual(key.PubKey())
	})
}

// Rotate makes key the signer key and deprecates the one it replaces.
func (a *ark) Rotate(key *btcec.PrivateKey, cutoff time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deprecated = append(a.deprecated, deprecatedKey{key: a.operator, cutoff: cutoff})
	a.operator = key
}

func (a *ark) Unreachable(on bool) {
	a.mu.Lock()
	a.unreachable = on
	a.mu.Unlock()
	if on {
		a.LoseBatchEvents()
	} else {
		a.ResumeBatchEvents()
	}
}

func (a *ark) ChargeIntentFee(sats int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.intentFee = feeProgram(sats)
}

func (a *ark) ChargeBoardingFee(sats int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.boardingFee = feeProgram(sats)
}

// Refuse has arkd answer err to every intent and transaction it is asked to sign, until nil.
func (a *ark) Refuse(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.refuse = err
}

func (a *ark) ResetCalls() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sinceRestart = arkCalls{}
}

func (a *ark) signerKeys() []*btcec.PrivateKey {
	keys := []*btcec.PrivateKey{a.operator}
	for _, d := range a.deprecated {
		keys = append(keys, d.key)
	}
	return keys
}

func feeProgram(sats int) string {
	if sats <= 0 {
		return ""
	}
	return fmt.Sprintf("%d.0", sats)
}

func newKey(scalar uint32) *btcec.PrivateKey {
	var s btcec.ModNScalar
	s.SetInt(scalar)
	return btcec.PrivKeyFromScalar(&s)
}
