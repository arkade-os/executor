package v1

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/arkade-os/executor/pkg/template/internal/asm"
	"github.com/arkade-os/executor/pkg/template/internal/contract"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/arkade-os/arkd/pkg/ark-lib/arkfee"
	"github.com/arkade-os/arkd/pkg/ark-lib/asset"
	"github.com/arkade-os/arkd/pkg/ark-lib/extension"
	"github.com/arkade-os/arkd/pkg/ark-lib/intent"
	"github.com/arkade-os/arkd/pkg/ark-lib/script"
	"github.com/arkade-os/arkd/pkg/ark-lib/txutils"
	"github.com/arkade-os/emulator/pkg/arkade"
	"github.com/arkade-os/executor/pkg/template/artifact"
	"github.com/arkade-os/executor/pkg/template/internal/failure"
	"github.com/arkade-os/executor/pkg/template/internal/model"
	"github.com/arkade-os/executor/pkg/template/packets"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

func TestFixtures(t *testing.T) {
	var ids map[string]string
	require.NoError(t, json.Unmarshal(fixture(t, "ids.json"), &ids))
	docs := artifacts(t)
	for _, name := range []string{
		"renew.json", "board.json", "counter.json", "vhtlc_claim.json", "vhtlc_refund.json",
		"claim.json", "onchain_release.json", "counter_seed.json", "minimal.json",
		"htlc.json", "htlc_onchain.json",
	} {
		t.Run(name, func(t *testing.T) {
			tmpl, err := Parse(fixture(t, name), docs)
			require.NoError(t, err)
			require.Equal(t, ids[name], tmpl.ID(), "a fixture changed: update ids.json")
		})
	}
}

func TestDefaults(t *testing.T) {
	renewal := parseFixture(t, "renew.json")
	require.Equal(t, model.Proof, renewal.Type())
	require.Equal(t, []model.Slot{{Name: "funds"}}, renewal.Inputs())
	require.Equal(
		t,
		[]artifact.Field{
			{Name: "exit_delay", Type: "int"},
			{Name: "max_fee", Type: "int"},
			{Name: "owner", Type: "pubkey"},
			{Name: "renewal_window", Type: "int"},
		},
		renewal.Variables(),
	)
	require.True(t, renewal.ContextFree())

	boarding := parseFixture(t, "board.json")
	require.Equal(
		t,
		[]model.Slot{
			{Name: "deposit", Onchain: true, Schedule: model.Schedule{MinConfirmations: 1}},
		},
		boarding.Inputs(),
	)
	require.Equal(t, []artifact.Field{
		{
			Name: "boarding_exit_delay", Type: "int",
		},
		{Name: "exit_delay", Type: "int"},
		{Name: "max_fee", Type: "int"},
		{Name: "owner", Type: "pubkey"},
		{Name: "renewal_window", Type: "int"},
	}, boarding.Variables())
	require.True(t, boarding.ContextFree())
	require.Len(t, boarding.Artifacts(), 2)
	require.Subset(
		t, boarding.Artifacts(), renewal.Artifacts(), "boards into the DelegatedVtxo definition",
	)
}

func TestProgramBinding(t *testing.T) {
	doc := fixture(t, "board.json")
	args := func(m map[string]any) map[string]any {
		return m["inputs"].([]any)[0].(map[string]any)["contract"].(map[string]any)["arguments"].(map[string]any)
	}
	for name, edit := range map[string]func(map[string]any){
		"unknown output": func(m map[string]any) { args(m)["renewalProgram"] = map[string]any{"program": "nope"} },
		"extra field":    func(m map[string]any) { args(m)["renewalProgram"] = map[string]any{"program": "funds", "x": 1} },
		"not bytes32":    func(m map[string]any) { args(m)["owner"] = map[string]any{"program": "funds"} },
		"script output": func(m map[string]any) {
			m["outputs"].([]any)[0].(map[string]any)["locking"] = "5120" + strings.Repeat("00", 32)
		},
		"program in output": func(m map[string]any) {
			c := m["outputs"].([]any)[0].(map[string]any)["locking"].(map[string]any)["contract"].(map[string]any)
			c["arguments"].(map[string]any)["owner"] = map[string]any{"program": "funds"}
		},
	} {
		_, err := Parse(edited(t, doc, edit), artifacts(t))
		require.ErrorIs(t, err, failure.ErrInvalidTemplate, name)
	}
}

func TestFixtureShapes(t *testing.T) {
	claim := parseFixture(t, "vhtlc_claim.json")
	require.Equal(t, model.Virtual, claim.Type())
	require.Equal(t, []string{"preimage"}, claim.Sealed())
	require.Len(t, claim.Variables(), 9)

	watch, err := parseFixture(t, "counter.json").Instantiate(model.Context{Keys: testKeys(t)})
	require.NoError(t, err, "a watch on two slots")
	require.NotEqual(t, watch.PkScript(0), watch.PkScript(1))
}

func TestRenewalAddress(t *testing.T) {
	keys := testKeys(t)
	fixtures := []struct {
		name     string
		template *Template
		params   renewalParams
		pkScript func(*testing.T, model.Keys, renewalParams) []byte
	}{
		{
			name: "standalone emulator", template: parseFixture(t, "renew.json"),
			params: defaultParams(t), pkScript: masterPkScript,
		},
		{
			name: "standalone emulator, exit in blocks", template: parseFixture(t, "renew.json"),
			params: renewalParams{
				owner:  testKey(t, 5),
				exit:   arklib.RelativeLocktime{Type: arklib.LocktimeTypeBlock, Value: 144},
				window: 86_400,
			},
			pkScript: masterPkScript,
		},
		{
			name: "standalone emulator, widest fee", template: parseFixture(t, "renew.json"),
			params: renewalParams{
				owner:  testKey(t, 6),
				exit:   arklib.RelativeLocktime{Type: arklib.LocktimeTypeSecond, Value: 1024},
				window: 1, maxFee: 1_000_000,
			},
			pkScript: masterPkScript,
		},
		{
			name: "arkd's tweaked key alone", template: arkdDefault(t, "renew.json"),
			params: defaultParams(t), pkScript: arkdRenewalPkScript,
		},
		{
			name:     "arkd's tweaked key alone, arkadec 0.2",
			template: arkdDefault(t, "compiler-0.2/renew.json"),
			params:   defaultParams(t), pkScript: arkdRenewalPkScript,
		},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			inst, err := f.template.Instantiate(
				model.Context{Keys: keys, Variables: f.params.vars(t)},
			)
			require.NoError(t, err)
			require.Equal(t, f.pkScript(t, keys, f.params), inst.PkScript(0))
		})
	}
}

func TestOfflineSpend(t *testing.T) {
	withoutEmulator := testKeys(t)
	withoutEmulator.Emulator = nil
	fixtures := []struct {
		name     string
		template *Template
		keys     model.Keys
	}{
		{name: "standalone emulator", template: parseFixture(t, "renew.json"), keys: testKeys(t)},
		{
			name:     "arkd next to a standalone emulator",
			template: arkdDefault(t, "renew.json"), keys: testKeys(t),
		},
		{name: "arkd alone", template: arkdDefault(t, "renew.json"), keys: withoutEmulator},
	}
	for _, f := range fixtures {
		t.Run(f.name, func(t *testing.T) {
			inst, err := f.template.Instantiate(
				model.Context{Keys: f.keys, Variables: defaultParams(t).vars(t)},
			)
			require.NoError(t, err)
			require.NoError(t, inst.OfflineSpend(false))
		})
	}
}

func TestRenewalDueAt(t *testing.T) {
	p := defaultParams(t)
	inst, err := parseFixture(
		t, "renew.json",
	).Instantiate(model.Context{Keys: testKeys(t), Variables: p.vars(t)})
	require.NoError(t, err)
	now := time.Now()
	expiry := now.Add(time.Hour)
	require.Equal(
		t, expiry.Add(-1024*time.Second),
		inst.DueAt(0, &model.Source{Expiry: expiry, CreatedAt: now.Add(-time.Hour)}, now),
	)
	// a window over half the life would pay a fee every batch
	require.Equal(
		t, expiry.Add(-5*time.Minute),
		inst.DueAt(0, &model.Source{Expiry: expiry, CreatedAt: expiry.Add(-10 * time.Minute)}, now),
	)

	p.maxFee = 0
	free, err := parseFixture(
		t, "renew.json",
	).Instantiate(model.Context{Keys: testKeys(t), Variables: p.vars(t)})
	require.NoError(t, err)
	require.Equal(
		t, expiry.Add(-1024*time.Second),
		free.DueAt(0, &model.Source{Expiry: expiry, CreatedAt: expiry.Add(-10 * time.Minute)}, now),
	)
}

func TestExpiryLead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fixture  string
		vars     map[string][]byte
		expected time.Duration
	}{
		{
			name: "renewal window", fixture: "renew.json", vars: defaultParams(t).vars(t),
			expected: 1024 * time.Second,
		},
		{name: "no expiry schedule", fixture: "minimal.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst, err := parseFixture(t, tc.fixture).Instantiate(
				model.Context{Keys: testKeys(t), Variables: tc.vars},
			)
			require.NoError(t, err)
			require.Equal(t, tc.expected, inst.ExpiryLead(0))
		})
	}
}

func TestRenewalVariableRanges(t *testing.T) {
	renewal := parseFixture(t, "renew.json")
	for name, edit := range map[string]func(map[string][]byte){
		"zero window":     func(v map[string][]byte) { v["renewal_window"] = asm.ScriptNum(0) },
		"negative window": func(v map[string][]byte) { v["renewal_window"] = asm.ScriptNum(-1) },
		"huge window":     func(v map[string][]byte) { v["renewal_window"] = asm.ScriptNum(1 << 32) },
		"negative fee":    func(v map[string][]byte) { v["max_fee"] = asm.ScriptNum(-1) },
	} {
		vars := defaultParams(t).vars(t)
		edit(vars)
		_, err := renewal.Instantiate(model.Context{Keys: testKeys(t), Variables: vars})
		require.ErrorIs(t, err, failure.ErrInvalidVariables, name)
	}
}

func TestRenewalCovenant(t *testing.T) {
	p := defaultParams(t)
	for _, f := range defaultFlavours(t) {
		t.Run(f.name, func(t *testing.T) {
			watch, err := f.renew.Instantiate(
				model.Context{Keys: f.keys, Variables: p.vars(t)},
			)
			require.NoError(t, err)
			vtxo := sourceWith(t, 100_000)
			lockTo(vtxo, watch.PkScript(0))
			vtxo.Expiry = time.Now().Add(time.Minute)
			vtxo.Assets = []model.Asset{{ID: assetID(9), Amount: 21}}
			sources := []*model.Source{vtxo}
			inst, err := f.renew.Instantiate(
				model.Context{Keys: f.keys, Variables: p.vars(t), Sources: sources},
			)
			require.NoError(t, err)
			act, err := inst.Build(sources, model.Fee{Dust: 330})
			require.NoError(t, err)
			require.Equal(
				t, watch.PkScript(0), act.Tx.UnsignedTx.TxOut[0].PkScript,
				"the renewed coin stays at the watched address",
			)

			require.NoError(t, runIntent(t, act, sources, 0, nil))
			cut := func(sats int64) func(*intentCheck) {
				return func(c *intentCheck) { c.tx.TxOut[0].Value -= sats }
			}
			require.NoError(t, runIntent(t, act, sources, 0, cut(1000)), "a fee up to max_fee")
			require.ErrorContains(
				t, runIntent(t, act, sources, 0, cut(1001)), "OP_VERIFY failed",
				"below input - max_fee",
			)
			assetsElsewhere := tamper{
				"assets missing", func(c *intentCheck) { moveAssets(t, c.tx, 1) }, "source assets",
			}
			for _, tp := range append(intentTampers(0), assetsElsewhere) {
				require.ErrorContains(
					t, runIntent(t, act, sources, 0, tp.edit), tp.reason, tp.name,
				)
			}

			charged := func(fee string) (*model.Action, error) {
				return inst.Build(sources, model.Fee{
					Dust: 330, Intent: arkfee.Config{IntentOffchainInputProgram: fee},
				})
			}
			paid, err := charged("1000.0")
			require.NoError(t, err)
			require.EqualValues(t, 99_000, paid.Tx.UnsignedTx.TxOut[0].Value)
			require.NoError(t, runIntent(t, paid, sources, 0, nil))
			_, err = charged("1001.0")
			require.ErrorIs(
				t, err, failure.ErrIneligible, "the template refuses a fee over max_fee",
			)
		})
	}
}

func TestBoardingCovenant(t *testing.T) {
	p := defaultParams(t)
	for _, f := range defaultFlavours(t) {
		t.Run(f.name, func(t *testing.T) {
			board := boarded(t, f.board, f.keys)
			out := board.act.Tx.UnsignedTx.TxOut[0]
			require.Equal(
				t, f.renewalPkScript(t, f.keys, p), out.PkScript,
				"boards into the renewal address of the same variables",
			)
			require.NoError(t, runIntent(t, board.act, board.sources, 0, nil))
			cut := func(sats int64) func(*intentCheck) {
				return func(c *intentCheck) { c.tx.TxOut[0].Value -= sats }
			}
			require.NoError(
				t, runIntent(t, board.act, board.sources, 0, cut(1000)), "a fee up to max_fee",
			)
			require.ErrorContains(
				t, runIntent(t, board.act, board.sources, 0, cut(1001)), "false stack entry",
				"below input - max_fee",
			)
			for _, tp := range intentTampers(0) {
				switch tp.name {
				case "too early":
					continue // an on-chain coin has no expiry
				case "script":
					tp.reason = "OP_EQUALVERIFY failed"
				}
				require.ErrorContains(
					t, runIntent(t, board.act, board.sources, 0, tp.edit), tp.reason, tp.name,
				)
			}
		})
	}
}

func TestBoardingThenRenewal(t *testing.T) {
	p := defaultParams(t)
	for _, f := range defaultFlavours(t) {
		t.Run(f.name, func(t *testing.T) {
			tx := boarded(t, f.board, f.keys).act.Tx.UnsignedTx
			// the settlement leaf keeps output 0: the renewal watch finds it, renewal after renewal
			for generation := range 2 {
				vtxo := &model.Source{
					Outpoint: wire.OutPoint{Hash: tx.TxHash()},
					Tx:       tx,
					Amount:   uint64(tx.TxOut[0].Value),
					Expiry:   time.Now().Add(time.Minute),
				}
				sources := []*model.Source{vtxo}
				inst, err := f.renew.Instantiate(
					model.Context{Keys: f.keys, Variables: p.vars(t), Sources: sources},
				)
				require.NoError(t, err, "generation %d", generation)
				act, err := inst.Build(sources, model.Fee{Dust: 330})
				require.NoError(t, err)
				require.NoError(t, runIntent(t, act, sources, 0, nil), "generation %d", generation)
				require.Equal(t, tx.TxOut[0].PkScript, act.Tx.UnsignedTx.TxOut[0].PkScript)
				tx = act.Tx.UnsignedTx
			}
		})
	}
}

func TestCollabExitCovenant(t *testing.T) {
	destination := append([]byte{txscript.OP_0, txscript.OP_DATA_20}, make([]byte, 20)...)
	elsewhere := append([]byte{txscript.OP_0, txscript.OP_DATA_20}, bytes.Repeat([]byte{1}, 20)...)
	variables := defaultParams(t).vars(t)
	delete(variables, "renewal_window")
	variables["dest_version"] = asm.ScriptNum(0)
	variables["dest_program"], variables["dest_script"] = destination[2:], destination
	fixtures := []struct {
		name string
		edit func(*intentCheck)
		err  string
	}{
		{name: "the whole coin to the destination"},
		{name: "a fee at the cap", edit: func(c *intentCheck) { c.tx.TxOut[1].Value -= 1000 }},
		{
			name: "a fee above the cap",
			edit: func(c *intentCheck) { c.tx.TxOut[1].Value -= 1001 }, err: "false stack entry",
		},
		{
			name: "another destination",
			edit: func(c *intentCheck) { c.tx.TxOut[1].PkScript = elsewhere },
			err:  "OP_EQUALVERIFY failed",
		},
		{
			name: "a payout that stays offchain",
			edit: func(c *intentCheck) { c.msg.OnchainOutputIndexes = []int{} },
			err:  "OP_EQUALVERIFY failed",
		},
	}
	for _, def := range arkdDefaults(t, "collab_exit.json") {
		t.Run(def.compiler, func(t *testing.T) {
			vtxo := sourceWith(t, 100_000)
			lockTo(vtxo, instantiateWith(t, def.template, variables).PkScript(0))
			sources := []*model.Source{vtxo}
			act, err := instantiateWith(t, def.template, variables, vtxo).
				Build(sources, model.Fee{Dust: 330})
			require.NoError(t, err)
			require.Equal(t, destination, act.Tx.UnsignedTx.TxOut[1].PkScript)
			for _, f := range fixtures {
				t.Run(f.name, func(t *testing.T) {
					err := runIntent(t, act, sources, 0, func(c *intentCheck) {
						c.msg.OnchainOutputIndexes = []int{1}
						if f.edit != nil {
							f.edit(c)
						}
					})
					if f.err != "" {
						require.ErrorContains(t, err, f.err)
						return
					}
					require.NoError(t, err)
				})
			}
		})
	}
}

func TestCounterIncrements(t *testing.T) {
	counter := parseFixture(t, "counter.json")
	require.Len(t, counter.Inputs(), 2)
	watch := instantiateBound(
		t, counter, 5,
	) // both coins from one transaction with packet 2 = 05 00 .. 00
	act, err := watch.inst.Build(watch.sources, model.Fee{Dust: 330})
	require.NoError(t, err)
	state, ok := packets.Find(act.Tx.UnsignedTx, packets.TypeState)
	require.True(t, ok)
	require.Equal(t, []byte{6, 0, 0, 0, 0, 0, 0, 0}, state)
	id, _ := hex.DecodeString(counter.ID())
	body, _ := packets.Find(act.Tx.UnsignedTx, packets.TypeAdvertisement)
	require.Equal(t, append(append([]byte{0x01, 0x24, 0x00}, id...), 0, 0, 1, 0), body)
}

func TestVHTLCAddress(t *testing.T) {
	v := vhtlcVector(t)
	// the address the ts-sdk derives for the same keys, delays and preimage hash
	inst := instantiateVHTLC(t, v.Operator, v.Vars)
	require.Equal(t, v.Tapscripts, inst.Tapscripts(0))
	require.Equal(t, v.PkScript, hex.EncodeToString(inst.PkScript(0)))
	require.Len(t, inst.Tapscripts(0), 9)
}

func TestCounterCovenant(t *testing.T) {
	counter := instantiateBound(t, parseFixture(t, "counter.json"), 5)
	act, err := counter.inst.Build(counter.sources, model.Fee{Dust: 330})
	require.NoError(t, err)
	for slot, name := range []string{"counter", "reserve"} {
		require.NoError(t, runIntent(t, act, counter.sources, slot, nil), name)
		// the reserve's covenant starts with 1 OP_DROP: its script, hence its output, differs from
		// the counter's
		swap := tamper{
			"outputs swapped",
			func(c *intentCheck) { c.tx.TxOut[0], c.tx.TxOut[1] = c.tx.TxOut[1], c.tx.TxOut[0] },
			"source script",
		}
		for _, tp := range append(tampers(t, slot, true), swap) {
			err := runIntent(t, act, counter.sources, slot, tp.edit)
			if name == "reserve" && (tp.name == "packet 2" || tp.name == "packet 2 absent") {
				require.NoError(t, err, "only the counter reads packet 2")
				continue
			}
			require.ErrorContains(t, err, tp.reason, "%s: %s", name, tp.name)
		}
	}
}

func TestVHTLCClaimCovenant(t *testing.T) {
	v := vhtlcVector(t)
	htlc := sourceWith(t, 100_000)
	lockTo(htlc, instantiateVHTLC(t, v.Operator, v.Vars).PkScript(0))
	inst := instantiateVHTLC(t, v.Operator, v.Vars, htlc)
	act, err := inst.Build([]*model.Source{htlc}, model.Fee{Dust: 330})
	require.NoError(t, err)

	require.NoError(t, spendEdited(t, act, htlc, nil))
	require.Error(
		t, spendEdited(t, act, htlc, func(tx *wire.MsgTx) { tx.TxOut[0].PkScript = otherScript }),
		"another program",
	)
	require.Error(
		t, spendEdited(t, act, htlc, func(tx *wire.MsgTx) { tx.TxOut[0].Value-- }),
		"one satoshi less",
	)
}

func TestHTLCCovenant(t *testing.T) {
	held := make([]byte, 34)
	for i := range held {
		held[i] = byte(i + 1)
	}
	lookedUp := slices.Clone(held[:32])
	slices.Reverse(lookedUp)
	gidx := asm.ScriptNum(int64(binary.LittleEndian.Uint16(held[32:])))
	lessSats := func(n int64) func(*testing.T, *wire.MsgTx) {
		return func(_ *testing.T, tx *wire.MsgTx) { tx.TxOut[0].Value -= n }
	}
	fixtures := []struct {
		name                                        string
		minClaimSat, claimFeeCapSat, minAssetAmount int64
		withoutAsset                                bool
		edit                                        func(*testing.T, *wire.MsgTx)
		ineligible                                  bool
		err                                         string
	}{
		{name: "the whole coin to the receiver"},
		{name: "a coin below the least amount", minClaimSat: 100_001, ineligible: true},
		{name: "a fee at the cap", claimFeeCapSat: 500, edit: lessSats(500)},
		{
			name: "a fee above the cap", claimFeeCapSat: 500, edit: lessSats(501),
			err: "OP_VERIFY failed",
		},
		{name: "the least amount", minClaimSat: 99_800, claimFeeCapSat: 500, edit: lessSats(200)},
		{
			name: "less than the least amount", minClaimSat: 99_800, claimFeeCapSat: 500,
			edit: lessSats(201), err: "OP_VERIFY failed",
		},
		{
			name: "another program",
			edit: func(_ *testing.T, tx *wire.MsgTx) { tx.TxOut[0].PkScript = otherScript },
			err:  "OP_EQUALVERIFY failed",
		},
		{
			name: "assets sent elsewhere",
			edit: func(t *testing.T, tx *wire.MsgTx) { moveAssets(t, tx, 1) },
			err:  "source assets",
		},
		{name: "the least asset amount", minAssetAmount: 21},
		{name: "less than the least asset amount", minAssetAmount: 22, ineligible: true},
		{
			name: "a coin without the asset", minAssetAmount: 21, withoutAsset: true,
			ineligible: true,
		},
		{name: "a coin without an asset it needs none of", withoutAsset: true},
	}
	for _, def := range arkdDefaults(t, "htlc.json") {
		t.Run(def.compiler, func(t *testing.T) {
			for _, f := range fixtures {
				t.Run(f.name, func(t *testing.T) {
					variables := htlcVariables(t, f.minClaimSat, f.claimFeeCapSat)
					variables["asset_txid"] = lookedUp
					variables["asset_gidx"] = gidx
					variables["min_asset_amount"] = asm.ScriptNum(f.minAssetAmount)
					htlc := sourceWith(t, 100_000)
					lockTo(htlc, instantiateWith(t, def.template, variables).PkScript(0))
					if !f.withoutAsset {
						htlc.Assets = []model.Asset{{ID: held, Amount: 21}}
					}
					act, err := instantiateWith(t, def.template, variables, htlc).
						Build([]*model.Source{htlc}, model.Fee{Dust: 330})
					if f.ineligible {
						require.ErrorIs(t, err, failure.ErrIneligible)
						require.NotErrorIs(t, err, failure.ErrUnaffordable)
						return
					}
					require.NoError(t, err)
					require.Equal(
						t, append([]byte{0x51, 0x20}, variables["receiver_program"]...),
						act.Tx.UnsignedTx.TxOut[0].PkScript,
					)
					require.EqualValues(t, 100_000, act.Tx.UnsignedTx.TxOut[0].Value)

					err = spendEdited(t, act, htlc, func(tx *wire.MsgTx) {
						if f.edit != nil {
							f.edit(t, tx)
						}
					})
					if f.err != "" {
						require.ErrorContains(t, err, f.err)
						return
					}
					require.NoError(t, err)
				})
			}
		})
	}
}

func TestHTLCOnchainCovenant(t *testing.T) {
	fixtures := []struct {
		name                                string
		minClaimSat, minAssetAmount, charge int64
		edit                                func(*wire.MsgTx)
		refused                             error
		err                                 string
	}{
		{name: "a fee below the cap", charge: 400},
		{name: "a fee at the cap", charge: 500},
		{name: "a fee above the cap", charge: 501, refused: failure.ErrUnaffordable},
		{name: "the least amount after the fee cap", minClaimSat: 99_500, charge: 500},
		{
			name: "a coin short of the least amount after the fee cap", minClaimSat: 99_501,
			charge: 400, refused: failure.ErrIneligible,
		},
		{
			name: "an asset minimum", minAssetAmount: 1, charge: 400,
			refused: failure.ErrIneligible,
		},
		{
			name: "a payout short of the cap", charge: 500,
			edit: func(tx *wire.MsgTx) { tx.TxOut[0].Value-- }, err: "OP_VERIFY failed",
		},
		{
			name: "another program", charge: 400,
			edit: func(tx *wire.MsgTx) { tx.TxOut[0].PkScript = otherScript },
			err:  "OP_EQUALVERIFY failed",
		},
	}
	for _, def := range arkdDefaults(t, "htlc_onchain.json") {
		t.Run(def.compiler, func(t *testing.T) {
			for _, f := range fixtures {
				t.Run(f.name, func(t *testing.T) {
					variables := htlcVariables(t, f.minClaimSat, 500)
					variables["min_asset_amount"] = asm.ScriptNum(f.minAssetAmount)
					htlc := sourceWith(t, 100_000)
					lockTo(htlc, instantiateWith(t, def.template, variables).PkScript(0))
					act, err := instantiateWith(t, def.template, variables, htlc).Build(
						[]*model.Source{htlc},
						model.Fee{Dust: 330, Onchain: func(int) uint64 { return uint64(f.charge) }},
					)
					if f.refused != nil {
						require.ErrorIs(t, err, f.refused)
						require.Equal(
							t, errors.Is(f.refused, failure.ErrUnaffordable),
							errors.Is(err, failure.ErrUnaffordable),
						)
						return
					}
					require.NoError(t, err)
					require.Equal(
						t, append([]byte{0x51, 0x20}, variables["receiver_program"]...),
						act.Tx.UnsignedTx.TxOut[0].PkScript,
					)
					require.Equal(t, 100_000-f.charge, act.Tx.UnsignedTx.TxOut[0].Value)

					err = spendEdited(t, act, htlc, f.edit)
					if f.err != "" {
						require.ErrorContains(t, err, f.err)
						return
					}
					require.NoError(t, err)
				})
			}
		})
	}
}

func TestIDHTLCOnchainV2(t *testing.T) {
	tmpl := parseFixture(t, "htlc_onchain_v2.json")
	require.Equal(t, onchainHTLCV2ID, tmpl.ID())
}

func TestBuildHTLCOnchainV2Destinations(t *testing.T) {
	tmpl := parseFixture(t, "htlc_onchain_v2.json")
	key := testKey(t, 6).SerializeCompressed()[1:]
	short := key[:20]
	for _, dest := range []struct {
		name    string
		version int64
		script  []byte
	}{
		{"P2TR", 1, append([]byte{0x51, 32}, key...)},
		{"P2WPKH", 0, append([]byte{0, 20}, short...)},
		{"P2WSH", 0, append([]byte{0, 32}, key...)},
		{"P2SH", -1, append(append([]byte{0xa9, 20}, short...), 0x87)},
		{"P2PKH", -1, append(append([]byte{0x76, 0xa9, 20}, short...), 0x88, 0xac)},
	} {
		t.Run(dest.name, func(t *testing.T) {
			vars := htlcVariables(t, 99_500, 500)
			vars["receiver_script"] = dest.script
			vars["receiver_version"] = asm.ScriptNum(dest.version)
			vars["receiver_program"] = dest.script[2:]
			if dest.version == -1 {
				digest := sha256.Sum256(dest.script)
				vars["receiver_program"] = digest[:]
			}
			htlc := sourceWith(t, 100_000)
			lockTo(htlc, instantiateWith(t, tmpl, vars).PkScript(0))
			inst := instantiateWith(t, tmpl, vars, htlc)
			build := func(estimate uint64) (*model.Action, error) {
				return inst.Build([]*model.Source{htlc}, model.Fee{
					Dust: 330, Onchain: func(int) uint64 { return estimate },
				})
			}
			act, err := build(400)
			require.NoError(t, err)
			require.EqualValues(t, 500, act.Fee)
			require.Equal(t, wire.NewTxOut(99_500, dest.script), act.Tx.UnsignedTx.TxOut[0])
			require.NoError(t, spendEdited(t, act, htlc, nil))
			for _, tc := range []struct {
				name  string
				delta int64
			}{
				{"one satoshi short", -1},
				{"one satoshi over", 1},
			} {
				t.Run("payout "+tc.name, func(t *testing.T) {
					require.Error(t, spendEdited(t, act, htlc, func(tx *wire.MsgTx) {
						tx.TxOut[0].Value += tc.delta
					}))
				})
				t.Run("funding "+tc.name, func(t *testing.T) {
					act.Tx.Inputs[0].WitnessUtxo.Value += tc.delta
					t.Cleanup(func() { act.Tx.Inputs[0].WitnessUtxo.Value -= tc.delta })
					require.Error(t, spendEdited(t, act, htlc, nil))
				})
			}
			require.Error(t, spendEdited(t, act, htlc, func(tx *wire.MsgTx) {
				tx.TxOut[0].PkScript[10] ^= 1
			}))
			if dest.version >= 0 {
				require.Error(t, spendEdited(t, act, htlc, func(tx *wire.MsgTx) {
					tx.TxOut[0].PkScript[0] ^= 0x51
				}))
			}
			_, err = build(501)
			require.ErrorIs(t, err, failure.ErrUnaffordable)
		})
	}
}

func TestBuildHTLCOnchainV2RefusesIneligibleCoins(t *testing.T) {
	tmpl := parseFixture(t, "htlc_onchain_v2.json")
	for _, tc := range []struct {
		name    string
		funding int64
		asset   int64
	}{
		{"funding one satoshi short", 99_999, 0},
		{"funding one satoshi over", 100_001, 0},
		{"an asset minimum", 100_000, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := htlcOnchainV2Variables(t, 500)
			vars["min_asset_amount"] = asm.ScriptNum(tc.asset)
			htlc := sourceWith(t, tc.funding)
			lockTo(htlc, instantiateWith(t, tmpl, vars).PkScript(0))
			_, err := instantiateWith(t, tmpl, vars, htlc).Build(
				[]*model.Source{htlc},
				model.Fee{Dust: 330, Onchain: func(int) uint64 { return 400 }},
			)
			require.ErrorIs(t, err, failure.ErrIneligible)
		})
	}
}

func TestInstantiateHTLCOnchainV2RefusesZeroFeeCap(t *testing.T) {
	tmpl := parseFixture(t, "htlc_onchain_v2.json")
	_, err := tmpl.Instantiate(model.Context{
		Keys: model.Keys{Operator: testKey(t, 3)}, Variables: htlcOnchainV2Variables(t, 0),
		Decrypt: func(ciphertext []byte) ([]byte, error) { return ciphertext, nil },
	})
	require.ErrorIs(t, err, failure.ErrInvalidVariables)
}

func TestInstantiateHTLCOnchainV2RefusesMismatchedReceiver(t *testing.T) {
	tmpl := parseFixture(t, "htlc_onchain_v2.json")
	long := bytes.Repeat([]byte{7}, 32)
	short := long[:20]
	pkh := append(append([]byte{0x76, 0xa9, 20}, short...), 0x88, 0xac)
	sh := append(append([]byte{0xa9, 20}, short...), 0x87)
	pkhHash, shHash := sha256.Sum256(pkh), sha256.Sum256(sh)
	unsupported := []byte{0x6a}
	unsupportedHash := sha256.Sum256(unsupported)
	for _, tc := range []struct {
		name    string
		script  []byte
		version int64
		program []byte
	}{
		{"P2WPKH wrong version", append([]byte{0, 20}, short...), 1, short},
		{"P2WPKH wrong program", append([]byte{0, 20}, short...), 0, make([]byte, 20)},
		{"P2WSH as taproot", append([]byte{0, 32}, long...), 1, long},
		{"taproot as P2WSH", append([]byte{0x51, 32}, long...), 0, long},
		{"P2PKH with P2SH digest", pkh, -1, shHash[:]},
		{"P2SH with P2PKH digest", sh, -1, pkhHash[:]},
		{"P2SH with payload only", sh, -1, short},
		{"P2PKH wrong version", pkh, 0, pkhHash[:]},
		{"unsupported legacy script", unsupported, -1, unsupportedHash[:]},
		{"malformed witness push", append([]byte{0, 32}, short...), 0, short},
		{"unsupported witness version", append([]byte{0x52, 32}, long...), 2, long},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := htlcVariables(t, 99_500, 500)
			vars["receiver_script"] = tc.script
			vars["receiver_version"] = asm.ScriptNum(tc.version)
			vars["receiver_program"] = tc.program
			_, err := tmpl.Instantiate(model.Context{
				Keys: model.Keys{Operator: testKey(t, 3)}, Variables: vars,
				Decrypt: func(ciphertext []byte) ([]byte, error) { return ciphertext, nil },
			})
			require.ErrorIs(t, err, failure.ErrInvalidVariables)
		})
	}
}

func TestBindHTLCOnchainV2ChecksOnlyTheRegisteredTemplate(t *testing.T) {
	registered := parseFixture(t, "htlc_onchain_v2.json")
	doc := edited(t, fixture(t, "htlc_onchain_v2.json"), func(m map[string]any) {
		schedule := m["delegation"].(map[string]any)["schedule"].(map[string]any)
		schedule["htlc"].(map[string]any)["min_confirmations"] = 2
	})
	other, err := Parse(doc, artifacts(t))
	require.NoError(t, err)
	require.NotEqual(t, registered.ID(), other.ID())
	require.Equal(t, registered.SpendID(), other.SpendID())
	vars := htlcOnchainV2Variables(t, 500)
	vars["receiver_script"][2] ^= 1
	b := model.Bindings{Keys: model.Keys{Operator: testKey(t, 3)}, Variables: vars}
	_, err = registered.Bind(b)
	require.ErrorIs(t, err, failure.ErrInvalidVariables)
	_, err = other.Bind(b)
	require.NoError(t, err)
}

func TestNonInteractiveClaimAddress(t *testing.T) {
	v := vhtlcVector(t)
	inst, err := instantiateNonInteractiveClaim(t, v, v.Tapscripts)
	require.NoError(t, err)
	require.Equal(
		t, v.PkScript, hex.EncodeToString(inst.PkScript(0)), "the ts-sdk ScriptV2 address",
	)
	require.Equal(t, v.Tapscripts, inst.Tapscripts(0))

	// the pre-timelocked-refund tree: ScriptV2 without nonInteractiveRefundWithoutReceiver, its
	// last leaf
	legacy := v.Tapscripts[:8]
	inst, err = instantiateNonInteractiveClaim(t, v, legacy)
	require.NoError(t, err)
	require.Equal(
		t, arkdScript(t, legacy), inst.PkScript(0), "the key arkd derives for the eight leaves",
	)
}

func TestNonInteractiveClaimNeedsTheClaimLeaf(t *testing.T) {
	v := vhtlcVector(t)
	// nonInteractiveClaim is the seventh leaf of vhtlc_claim.json
	without := append(slices.Clone(v.Tapscripts[:6]), v.Tapscripts[7:]...)
	_, err := instantiateNonInteractiveClaim(t, v, without)
	require.ErrorIs(t, err, failure.ErrIneligible)

	other := v
	other.Preimage = strings.Repeat("08", 32)
	_, err = instantiateNonInteractiveClaim(t, other, v.Tapscripts)
	require.ErrorIs(
		t,
		err,
		failure.ErrIneligible,
		"another preimage hashes to a leaf the tree lacks",
	)
}

func TestNonInteractiveClaimCovenant(t *testing.T) {
	v := vhtlcVector(t)
	htlc := sourceWith(t, 100_000)
	watch, err := instantiateNonInteractiveClaim(t, v, v.Tapscripts)
	require.NoError(t, err)
	lockTo(htlc, watch.PkScript(0))
	inst, err := instantiateNonInteractiveClaim(t, v, v.Tapscripts, htlc)
	require.NoError(t, err)
	act, err := inst.Build([]*model.Source{htlc}, model.Fee{Dust: 330})
	require.NoError(t, err)

	require.NoError(t, spendEdited(t, act, htlc, nil))
	require.Equal(
		t, "5120"+v.ReceiverProgram, hex.EncodeToString(act.Tx.UnsignedTx.TxOut[0].PkScript),
	)
	require.Error(
		t, spendEdited(t, act, htlc, func(tx *wire.MsgTx) { tx.TxOut[0].PkScript = otherScript }),
		"another program",
	)
	require.Error(
		t, spendEdited(t, act, htlc, func(tx *wire.MsgTx) { tx.TxOut[0].Value-- }),
		"less than the input",
	)
}

func TestNonInteractiveClaimTerms(t *testing.T) {
	v := vhtlcVector(t)
	tests := []struct {
		name  string
		terms []byte
		err   error
	}{
		{
			name:  "the receiver and the amount sealed",
			terms: claimTerms(t, v, v.ReceiverProgram, 100_000),
		},
		{
			name:  "another receiver sealed",
			terms: claimTerms(t, v, hex.EncodeToString(otherScript[2:]), 100_000),
			err:   failure.ErrIneligible,
		},
		{
			name:  "a funding short of the amount sealed",
			terms: claimTerms(t, v, v.ReceiverProgram, 100_001), err: failure.ErrIneligible,
		},
		{
			name:  "no amount sealed",
			terms: claimTerms(t, v, v.ReceiverProgram, 0), err: failure.ErrIneligible,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			htlc := sourceWith(t, 100_000)
			watch, err := instantiateClaimUnder(t, v, v.Tapscripts, tt.terms)
			require.NoError(t, err)
			lockTo(htlc, watch.PkScript(0))
			inst, err := instantiateClaimUnder(t, v, v.Tapscripts, tt.terms, htlc)
			require.NoError(t, err)
			_, err = inst.Build([]*model.Source{htlc}, model.Fee{Dust: 330})
			require.ErrorIs(t, err, tt.err)
		})
	}
}

func TestNonInteractiveClaimTrigger(t *testing.T) {
	v := vhtlcVector(t)
	enc, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	program, err := hex.DecodeString(v.ReceiverProgram)
	require.NoError(t, err)
	cov, err := asm.Assemble(
		nonInteractiveClaimCovenant,
		func(string) (asm.Value, error) { return asm.Value{Type: "bytes32", Raw: program}, nil },
	)
	require.NoError(t, err)
	tree, err := txutils.TapTree(v.Tapscripts).Encode()
	require.NoError(t, err)
	pkScript, err := hex.DecodeString(v.PkScript)
	require.NoError(t, err)

	ptx, _ := streamed(t, tlv(1, []byte{1, 2, 3}, 2, cov, 3, enc.PubKey().SerializeCompressed()))
	ptx.UnsignedTx.TxOut[0].PkScript = pkScript
	ptx.Outputs[0].TaprootTapTree = tree
	got, err := parseFixture(t, "claim.json").Triggers()[0].Match(
		ptx, model.TriggerKeys{Sealing: enc.PubKey()}, nil, nil,
	)
	require.NoError(t, err)
	require.Equal(t, []model.Capture{{Output: 0, Outputs: []int{0}, Variables: map[string]string{
		"terms": "010203", "receiver_program": v.ReceiverProgram,
		"taptree": hex.EncodeToString(tree),
	}}}, got)

	ptx.UnsignedTx.TxOut[0].Value = 999
	_, err = parseFixture(t, "claim.json").Triggers()[0].Match(
		ptx, model.TriggerKeys{Sealing: enc.PubKey()}, nil, nil,
	)
	require.ErrorIs(t, err, failure.ErrNoMatch, "a coin below 1000 sats is not claimed")
}

func TestCounterSeedCovenant(t *testing.T) {
	keys := testKeys(t)
	counter := parseFixture(t, "counter.json")
	var programs [][]byte
	for i := range counter.inputs {
		c, err := contract.Build(counter.inputs[i].contract.def, nil, keys, nil)
		require.NoError(t, err)
		programs = append(programs, c.PkScript[2:])
	}
	vars := map[string][]byte{"counter_program": programs[0], "reserve_program": programs[1]}
	seed := parseFixture(t, "counter_seed.json")
	watch, err := seed.Instantiate(model.Context{Keys: keys, Variables: vars})
	require.NoError(t, err)
	deposit := sourceWith(t, 20_000)
	lockTo(deposit, watch.PkScript(0))
	deposit.Confirms = 1
	inst, err := seed.Instantiate(
		model.Context{Keys: keys, Variables: vars, Sources: []*model.Source{deposit}},
	)
	require.NoError(t, err)
	act, err := inst.Build([]*model.Source{deposit}, model.Fee{Dust: 330})
	require.NoError(t, err)

	out := act.Tx.UnsignedTx.TxOut
	require.Equal(t, append([]byte{0x51, 0x20}, programs[0]...), out[0].PkScript)
	require.Equal(t, append([]byte{0x51, 0x20}, programs[1]...), out[1].PkScript)
	require.Equal(t, []int64{10_000, 10_000}, []int64{out[0].Value, out[1].Value})
	state, _ := packets.Find(act.Tx.UnsignedTx, packets.TypeState)
	require.Equal(t, []byte{5, 0, 0, 0, 0, 0, 0, 0}, state)
	id, _ := hex.DecodeString(counter.ID())
	ad, _ := packets.Find(act.Tx.UnsignedTx, packets.TypeAdvertisement)
	require.Equal(t, append(append([]byte{0x01, 0x24, 0x00}, id...), 0, 0, 1, 0), ad)

	sources := []*model.Source{deposit}
	require.NoError(t, runIntent(t, act, sources, 0, nil))
	swap := tamper{
		"outputs swapped",
		func(c *intentCheck) { c.tx.TxOut[0], c.tx.TxOut[1] = c.tx.TxOut[1], c.tx.TxOut[0] },
		"OP_EQUALVERIFY failed",
	}
	reserve := tamper{
		"reserve script", func(c *intentCheck) { c.tx.TxOut[1].PkScript = otherScript },
		"OP_EQUALVERIFY failed",
	}
	short := tamper{
		"reserve value -1", func(c *intentCheck) { c.tx.TxOut[1].Value-- }, "false stack entry",
	}
	for _, tp := range append(tampers(t, 0, false), swap, reserve, short) {
		if tp.name == "expiry" {
			continue // an on-chain coin has no expiry
		}
		require.ErrorContains(t, runIntent(t, act, sources, 0, tp.edit), tp.reason, tp.name)
	}
}

var otherScript = append([]byte{0x51, 0x20}, make([]byte, 32)...)

const batchCosignerHex = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"

type renewalParams struct {
	owner          *btcec.PublicKey
	exit           arklib.RelativeLocktime
	window, maxFee int64
}

func defaultParams(t *testing.T) renewalParams {
	return renewalParams{
		owner:  testKey(t, 2),
		exit:   arklib.RelativeLocktime{Type: arklib.LocktimeTypeSecond, Value: 512},
		window: 1024,
		maxFee: 1000,
	}
}

func (p renewalParams) vars(t *testing.T) map[string][]byte {
	t.Helper()
	seq, err := arklib.BIP68Sequence(p.exit)
	require.NoError(t, err)
	return map[string][]byte{
		"owner": p.owner.SerializeCompressed(), "exit_delay": asm.ScriptNum(int64(seq)),
		"renewal_window": asm.ScriptNum(p.window), "max_fee": asm.ScriptNum(p.maxFee),
	}
}

// masterCovenant is master's buildArkadeScript in its fee-check form, the only one renew.json
// keeps, without the batch cosigner check.
func masterCovenant(t *testing.T, window, maxFee int64) []byte {
	t.Helper()
	s, err := registersBeforeExpiry(window).
		AddOp(arkade.OP_PUSHCURRENTINPUTINDEX).
		AddOp(arkade.OP_1SUB).
		AddOp(arkade.OP_INSPECTOUTPUTVALUE).AddInt64(maxFee).AddOp(arkade.OP_ADD).
		AddOp(arkade.OP_PUSHCURRENTINPUTINDEX).
		AddOp(arkade.OP_INSPECTINPUTVALUE).
		AddOp(arkade.OP_GREATERTHANOREQUAL).AddOp(txscript.OP_VERIFY).
		AddOp(arkade.OP_PUSHCURRENTINPUTINDEX).
		AddOp(arkade.OP_1SUB).
		AddInt64(arkade.TunnelScriptPubKey | arkade.TunnelAssets).
		AddInt64(0).AddOp(arkade.OP_TUNNEL).
		Script()
	require.NoError(t, err)
	return s
}

func arkadecCovenant(t *testing.T, window, maxFee int64) []byte {
	t.Helper()
	s, err := registersBeforeExpiry(window).
		AddOp(arkade.OP_PUSHCURRENTINPUTINDEX).AddInt64(1).AddOp(arkade.OP_SUB).
		AddOp(txscript.OP_DUP).
		AddOp(arkade.OP_INSPECTOUTPUTVALUE).AddInt64(maxFee).AddOp(arkade.OP_ADD).
		AddOp(arkade.OP_PUSHCURRENTINPUTINDEX).
		AddOp(arkade.OP_INSPECTINPUTVALUE).
		AddOp(arkade.OP_GREATERTHANOREQUAL).AddOp(txscript.OP_VERIFY).
		AddInt64(arkade.TunnelScriptPubKey | arkade.TunnelAssets).
		AddInt64(0).AddOp(arkade.OP_TUNNEL).
		Script()
	require.NoError(t, err)
	return s
}

func registersBeforeExpiry(window int64) *txscript.ScriptBuilder {
	return txscript.NewScriptBuilder().
		AddOp(arkade.OP_PUSHEXPIRY).
		AddInt64(window).AddOp(arkade.OP_SUB).AddOp(arkade.OP_CHECKTIME).AddOp(txscript.OP_VERIFY).
		AddData([]byte("type")).AddOp(arkade.OP_INSPECTINTENTMESSAGE).AddOp(txscript.OP_VERIFY).
		AddData([]byte(intent.IntentMessageTypeRegister)).AddOp(arkade.OP_EQUALVERIFY).
		AddData([]byte("onchain_output_indexes")).
		AddOp(arkade.OP_INSPECTINTENTMESSAGE).AddOp(txscript.OP_VERIFY).
		AddData([]byte("[]")).AddOp(arkade.OP_EQUALVERIFY)
}

// masterPkScript is master's tree around the batch cosigner leaf, with the forfeit leaf of ark's
// default vtxo script first.
func masterPkScript(t *testing.T, keys model.Keys, p renewalParams) []byte {
	t.Helper()
	cov := masterCovenant(t, p.window, p.maxFee)
	tweaked := arkade.ComputeArkadeScriptPublicKey(keys.Emulator, arkade.ArkadeScriptHash(cov))
	forfeit, exit := ownerClosures(keys, p)
	return closuresPkScript(
		t, forfeit, exit,
		&script.MultisigClosure{PubKeys: []*btcec.PublicKey{keys.Operator, tweaked}},
	)
}

func arkdRenewalPkScript(t *testing.T, keys model.Keys, p renewalParams) []byte {
	t.Helper()
	cov := arkadecCovenant(t, p.window, p.maxFee)
	tweaked := arkade.ComputeArkadeScriptPublicKey(keys.Operator, arkade.ArkadeScriptHash(cov))
	forfeit, exit := ownerClosures(keys, p)
	return closuresPkScript(
		t, &script.MultisigClosure{PubKeys: []*btcec.PublicKey{tweaked}}, forfeit, exit,
	)
}

func ownerClosures(keys model.Keys, p renewalParams) (forfeit, exit script.Closure) {
	return &script.MultisigClosure{PubKeys: []*btcec.PublicKey{p.owner, keys.Operator}},
		&script.CSVMultisigClosure{
			MultisigClosure: script.MultisigClosure{PubKeys: []*btcec.PublicKey{p.owner}},
			Locktime:        p.exit,
		}
}

func closuresPkScript(t *testing.T, closures ...script.Closure) []byte {
	t.Helper()
	vtxo := script.TapscriptsVtxoScript{Closures: closures}
	tapKey, _, err := vtxo.TapTree()
	require.NoError(t, err)
	pk, err := script.P2TRScript(tapKey)
	require.NoError(t, err)
	return pk
}

type defaultFlavour struct {
	name            string
	renew, board    *Template
	keys            model.Keys
	renewalPkScript func(*testing.T, model.Keys, renewalParams) []byte
}

func defaultFlavours(t *testing.T) []defaultFlavour {
	t.Helper()
	return []defaultFlavour{
		{
			name: "standalone emulator", keys: testKeys(t), renewalPkScript: masterPkScript,
			renew: parseFixture(t, "renew.json"), board: parseFixture(t, "board.json"),
		},
		{
			name: "arkd", keys: model.Keys{Operator: testKey(t, 3)},
			renewalPkScript: arkdRenewalPkScript,
			renew:           arkdDefault(t, "renew.json"), board: arkdDefault(t, "board.json"),
		},
		{
			name: "arkd, arkadec 0.2", keys: model.Keys{Operator: testKey(t, 3)},
			renewalPkScript: arkdRenewalPkScript,
			renew:           arkdDefault(t, "compiler-0.2/renew.json"),
			board:           arkdDefault(t, "compiler-0.2/board.json"),
		},
	}
}

type compiledDefault struct {
	compiler string
	template *Template
}

func arkdDefaults(t *testing.T, name string) []compiledDefault {
	t.Helper()
	return []compiledDefault{
		{compiler: "arkadec 0.3", template: arkdDefault(t, name)},
		{compiler: "arkadec 0.2", template: arkdDefault(t, "compiler-0.2/"+name)},
	}
}

func arkdDefault(t *testing.T, name string) *Template {
	t.Helper()
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "templates", name))
	require.NoError(t, err)
	tmpl, err := Parse(doc, artifacts(t))
	require.NoError(t, err)
	return tmpl
}

func spendEdited(
	t *testing.T, act *model.Action, spent *model.Source, edit func(*wire.MsgTx),
) error {
	t.Helper()
	ptx := *act.Tx
	ptx.UnsignedTx = act.Tx.UnsignedTx.Copy()
	if edit != nil {
		edit(ptx.UnsignedTx)
	}
	return execute(t, &ptx, prevouts{
		outs: map[wire.OutPoint]*wire.TxOut{spent.Outpoint: act.Tx.Inputs[0].WitnessUtxo},
		txs:  map[wire.OutPoint]*wire.MsgTx{spent.Outpoint: spent.Tx},
	}, 0)
}

type boundInstance struct {
	inst    *Instance
	sources []*model.Source
	act     *model.Action
}

// instantiateBound's source holds counter in packet 2 and advertises tmpl for outputs 0 and 1.
func instantiateBound(t *testing.T, tmpl *Template, counter uint64) boundInstance {
	t.Helper()
	keys := testKeys(t)
	r := packets.Record{Outputs: []uint16{0, 1}}
	_, err := hex.Decode(r.Template[:], []byte(tmpl.ID()))
	require.NoError(t, err)
	ad, err := packets.EncodeAdvertisement([]packets.Record{r})
	require.NoError(t, err)

	tx := wire.NewMsgTx(3)
	tx.AddTxIn(&wire.TxIn{PreviousOutPoint: wire.OutPoint{Index: 1}})
	for _, in := range tmpl.inputs {
		c, err := contract.Build(in.contract.def, nil, keys, nil)
		require.NoError(t, err)
		tx.AddTxOut(wire.NewTxOut(100_000, c.PkScript))
	}
	ext, err := extension.Extension{
		packets.Raw(packets.TypeState, binary.LittleEndian.AppendUint64(nil, counter)),
		packets.Raw(packets.TypeAdvertisement, ad),
	}.TxOut()
	require.NoError(t, err)
	tx.AddTxOut(ext)

	var sources []*model.Source
	for i := range tmpl.inputs {
		sources = append(sources, &model.Source{
			Outpoint: wire.OutPoint{
				Hash: tx.TxHash(), Index: uint32(i),
			},
			Tx:     tx,
			Amount: 100_000,
			Expiry: time.Now().Add(time.Minute),
		})
	}
	inst, err := tmpl.Instantiate(model.Context{Keys: keys, Sources: sources})
	require.NoError(t, err)
	return boundInstance{inst: inst, sources: sources}
}

// the sealed preimage is its own ciphertext, opened by an identity decryption
func instantiateVHTLC(
	t *testing.T, operator string, vars map[string]string, sources ...*model.Source,
) *Instance {
	t.Helper()
	raw, err := hex.DecodeString(operator)
	require.NoError(t, err)
	key, err := btcec.ParsePubKey(raw)
	require.NoError(t, err)
	values := map[string][]byte{}
	for n, h := range vars {
		values[n], err = hex.DecodeString(h)
		require.NoError(t, err)
	}
	c := model.Context{
		Keys:      model.Keys{Operator: key, Emulator: testKey(t, 3)},
		Variables: values,
		Decrypt:   func(ciphertext []byte) ([]byte, error) { return ciphertext, nil },
	}
	if len(sources) > 0 {
		c.Sources = sources
	}
	inst, err := parseFixture(t, "vhtlc_claim.json").Instantiate(c)
	require.NoError(t, err)
	return inst
}

// boarded is the boarding of a 100,000-satoshi deposit under defaultParams.
func boarded(t *testing.T, boarding *Template, keys model.Keys) boundInstance {
	t.Helper()
	vars := defaultParams(t).vars(t)
	vars["boarding_exit_delay"] = asm.ScriptNum(1<<22 | 2) // 1024 seconds, in BIP 68
	watch, err := boarding.Instantiate(model.Context{Keys: keys, Variables: vars})
	require.NoError(t, err)
	deposit := sourceWith(t, 100_000)
	lockTo(deposit, watch.PkScript(0))
	deposit.Confirms = 1
	inst, err := boarding.Instantiate(
		model.Context{Keys: keys, Variables: vars, Sources: []*model.Source{deposit}},
	)
	require.NoError(t, err)
	act, err := inst.Build([]*model.Source{deposit}, model.Fee{Dust: 330})
	require.NoError(t, err)
	return boundInstance{inst: inst, sources: []*model.Source{deposit}, act: act}
}

// intentCheck is what the emulator executes an intent covenant against.
type intentCheck struct {
	tx     *wire.MsgTx
	msg    intent.RegisterMessage
	expiry time.Time
}

// tamper is a dishonest variant of an intent and the failure the covenant must report.
type tamper struct {
	name   string
	edit   func(*intentCheck)
	reason string
}

// intentTampers break the checks of the default covenants on output out.
func intentTampers(out int) []tamper {
	return []tamper{
		{
			"script", func(c *intentCheck) { c.tx.TxOut[out].PkScript = otherScript },
			"source script",
		},
		{
			"delete intent", func(c *intentCheck) { c.msg.Type = intent.IntentMessageTypeDelete },
			"OP_EQUALVERIFY failed",
		},
		{
			"onchain output", func(c *intentCheck) { c.msg.OnchainOutputIndexes = []int{out} },
			"OP_EQUALVERIFY failed",
		},
		{
			"too early", func(c *intentCheck) { c.expiry = time.Now().Add(2 * time.Hour) },
			"OP_VERIFY failed",
		},
	}
}

// tunnel is when the covenant keeps output out with OP_TUNNEL rather than comparing it.
func tampers(t *testing.T, out int, tunnel bool) []tamper {
	other := append([]byte{0x01, 0x22, 0x00}, make([]byte, 34)...)
	value, script := "false stack entry", "OP_EQUALVERIFY failed"
	if tunnel {
		value, script = "source value", "source script"
	}
	return []tamper{
		{"value -1", func(c *intentCheck) { c.tx.TxOut[out].Value-- }, value},
		{"value +1", func(c *intentCheck) { c.tx.TxOut[out].Value++ }, value},
		{"script", func(c *intentCheck) { c.tx.TxOut[out].PkScript = otherScript }, script},
		{
			"packet 2",
			func(c *intentCheck) { setPacket(t, c.tx, packets.TypeState, []byte{7, 0, 0, 0, 0, 0, 0, 0}) },
			"OP_EQUALVERIFY failed",
		},
		{
			"packet 2 absent", func(c *intentCheck) { setPacket(t, c.tx, packets.TypeState, nil) },
			"OP_VERIFY failed",
		},
		{
			"advertisement",
			func(c *intentCheck) { setPacket(t, c.tx, packets.TypeAdvertisement, other) },
			"OP_EQUALVERIFY failed",
		},
		{
			"advertisement absent",
			func(c *intentCheck) { setPacket(t, c.tx, packets.TypeAdvertisement, nil) },
			"OP_VERIFY failed",
		},
		{
			"second cosigner",
			func(c *intentCheck) {
				c.msg.CosignersPublicKeys = append(c.msg.CosignersPublicKeys, batchCosignerHex)
			},
			"OP_VERIFY failed",
		},
		{"other cosigner", func(c *intentCheck) {
			c.msg.CosignersPublicKeys = []string{
				hex.EncodeToString(testKey(t, 7).SerializeCompressed()),
			}
		}, "OP_EQUALVERIFY failed"},
		{
			"no cosigner", func(c *intentCheck) { c.msg.CosignersPublicKeys = []string{} },
			"OP_VERIFY failed",
		},
		{
			"delete intent", func(c *intentCheck) { c.msg.Type = intent.IntentMessageTypeDelete },
			"OP_EQUALVERIFY failed",
		},
		{
			"onchain output", func(c *intentCheck) { c.msg.OnchainOutputIndexes = []int{out} },
			"OP_EQUALVERIFY failed",
		},
		{
			"expiry", func(c *intentCheck) { c.expiry = time.Now().Add(2 * time.Hour) },
			"OP_VERIFY failed",
		},
	}
}

// runIntent shifts template inputs and extension input references by one, as the emulator sees the
// proof.
func runIntent(
	t *testing.T, act *model.Action, sources []*model.Source, slot int, edit func(*intentCheck),
) error {
	t.Helper()
	c := &intentCheck{
		tx: act.Tx.UnsignedTx.Copy(),
		msg: intent.RegisterMessage{
			BaseMessage:          intent.BaseMessage{Type: intent.IntentMessageTypeRegister},
			OnchainOutputIndexes: []int{},
			CosignersPublicKeys:  []string{batchCosignerHex},
		},
		expiry: time.Now().Add(time.Minute),
	}
	if edit != nil {
		edit(c)
	}
	msg, err := c.msg.Encode()
	require.NoError(t, err)

	ins := make([]intent.Input, len(c.tx.TxIn))
	for i, in := range c.tx.TxIn {
		ins[i] = intent.Input{
			OutPoint: &in.PreviousOutPoint, Sequence: in.Sequence,
			WitnessUtxo: act.Tx.Inputs[i].WitnessUtxo,
		}
	}
	outs := slices.Clone(c.tx.TxOut)
	outs[act.Extension] = shiftedExtension(t, c.tx)
	proof, err := intent.New(msg, ins, outs)
	require.NoError(t, err)

	ptx := &proof.Packet
	f := prevouts{outs: map[wire.OutPoint]*wire.TxOut{}, txs: map[wire.OutPoint]*wire.MsgTx{}}
	for i, in := range ptx.UnsignedTx.TxIn {
		ptx.Inputs[i].TaprootLeafScript = act.Tx.Inputs[max(i-1, 0)].TaprootLeafScript
		f.outs[in.PreviousOutPoint] = ptx.Inputs[i].WitnessUtxo
		if i == 0 {
			f.txs[in.PreviousOutPoint] = &wire.MsgTx{
				TxOut: []*wire.TxOut{ptx.Inputs[0].WitnessUtxo},
			}
			continue
		}
		f.txs[in.PreviousOutPoint] = sources[i-1].Tx
	}
	return execute(
		t, ptx, f, slot+1, arkade.WithIntentMessage(msg), arkade.WithExpiry(c.expiry.Unix()),
	)
}

func execute(
	t *testing.T, ptx *psbt.Packet, f prevouts, vin int, opts ...arkade.ExecuteOption,
) error {
	t.Helper()
	emu, err := arkade.FindEmulatorPacket(ptx.UnsignedTx)
	require.NoError(t, err)
	i := slices.IndexFunc(emu, func(e arkade.EmulatorEntry) bool { return int(e.Vin) == vin })
	require.GreaterOrEqual(t, i, 0, "no emulator entry for input %d", vin)
	s, err := arkade.ReadArkadeScript(ptx, testKey(t, 3), emu[i])
	require.NoError(t, err)
	return s.Execute(ptx.UnsignedTx, f, vin, opts...)
}

// shiftedExtension is tx's extension with emulator entries and asset inputs moved one input up.
func shiftedExtension(t *testing.T, tx *wire.MsgTx) *wire.TxOut {
	t.Helper()
	ext, err := extension.NewExtensionFromTx(tx)
	require.NoError(t, err)
	emu, err := arkade.FindEmulatorPacket(tx)
	require.NoError(t, err)
	for i := range emu {
		emu[i].Vin++
	}
	shifted, err := arkade.NewPacket(emu...)
	require.NoError(t, err)
	for k, p := range ext {
		switch p.Type() {
		case arkade.PacketType:
			ext[k] = shifted
		case asset.PacketType:
			assets := ext.GetAssetPacket()
			for g := range assets {
				for i := range assets[g].Inputs {
					assets[g].Inputs[i].Vin++
				}
			}
			ext[k] = assets
		}
	}
	out, err := ext.TxOut()
	require.NoError(t, err)
	return out
}

// moveAssets sends every asset output of tx to vout.
func moveAssets(t *testing.T, tx *wire.MsgTx, vout uint16) {
	t.Helper()
	ext, err := extension.NewExtensionFromTx(tx)
	require.NoError(t, err)
	k := slices.IndexFunc(
		ext, func(p extension.Packet) bool { return p.Type() == asset.PacketType },
	)
	require.GreaterOrEqual(t, k, 0)
	assets := ext.GetAssetPacket()
	for g := range assets {
		for i := range assets[g].Outputs {
			assets[g].Outputs[i].Vout = vout
		}
	}
	ext[k] = assets
	out, err := ext.TxOut()
	require.NoError(t, err)
	i := slices.IndexFunc(
		tx.TxOut, func(o *wire.TxOut) bool { return extension.IsExtension(o.PkScript) },
	)
	tx.TxOut[i] = out
}

// setPacket removes the packet when body is nil.
func setPacket(t *testing.T, tx *wire.MsgTx, typ uint8, body []byte) {
	t.Helper()
	ext, err := extension.NewExtensionFromTx(tx)
	require.NoError(t, err)
	k := slices.IndexFunc(ext, func(p extension.Packet) bool { return p.Type() == typ })
	require.GreaterOrEqual(t, k, 0)
	if body == nil {
		ext = slices.Delete(ext, k, k+1)
	} else {
		ext[k] = packets.Raw(typ, body)
	}
	out, err := ext.TxOut()
	require.NoError(t, err)
	i := slices.IndexFunc(
		tx.TxOut, func(o *wire.TxOut) bool { return extension.IsExtension(o.PkScript) },
	)
	tx.TxOut[i] = out
}

// prevouts serves spent outputs and the transactions that created them, as the emulator's fetcher.
type prevouts struct {
	outs map[wire.OutPoint]*wire.TxOut
	txs  map[wire.OutPoint]*wire.MsgTx
}

func (p prevouts) FetchPrevOutput(op wire.OutPoint) *wire.TxOut { return p.outs[op] }

func (p prevouts) FetchPrevOutArkTx(op wire.OutPoint) *wire.MsgTx { return p.txs[op] }

func (p prevouts) FetchVtxoPrevOutPkScript(op wire.OutPoint) []byte {
	if tx := p.txs[op]; tx != nil && int(op.Index) < len(tx.TxOut) {
		return tx.TxOut[op.Index].PkScript
	}
	return nil
}

type vhtlcVec struct {
	Operator, Preimage, ReceiverProgram, PkScript string
	Tapscripts                                    []string
	Vars                                          map[string]string
}

func htlcVariables(t *testing.T, minClaimSat, claimFeeCapSat int64) map[string][]byte {
	t.Helper()
	return map[string][]byte{
		"sender":             testKey(t, 4).SerializeCompressed(),
		"receiver":           testKey(t, 5).SerializeCompressed(),
		"preimage":           bytes.Repeat([]byte{7}, 32),
		"refund_locktime":    asm.ScriptNum(500_000_001),
		"claim_delay":        asm.ScriptNum(144),
		"joint_refund_delay": asm.ScriptNum(288),
		"solo_refund_delay":  asm.ScriptNum(432),
		"receiver_program":   bytes.Repeat([]byte{0x51}, 32),
		"sender_program":     bytes.Repeat([]byte{0x52}, 32),
		"min_claim_sat":      asm.ScriptNum(minClaimSat),
		"claim_fee_cap_sat":  asm.ScriptNum(claimFeeCapSat),
		"asset_txid":         make([]byte, 32),
		"asset_gidx":         asm.ScriptNum(0),
		"min_asset_amount":   asm.ScriptNum(0),
	}
}

func htlcOnchainV2Variables(t *testing.T, feeCap int64) map[string][]byte {
	t.Helper()
	vars := htlcVariables(t, 99_500, feeCap)
	vars["receiver_version"] = asm.ScriptNum(1)
	vars["receiver_script"] = append([]byte{0x51, 32}, vars["receiver_program"]...)
	return vars
}

func instantiateWith(
	t *testing.T, tmpl *Template, variables map[string][]byte, sources ...*model.Source,
) *Instance {
	t.Helper()
	inst, err := tmpl.Instantiate(model.Context{
		Keys: model.Keys{Operator: testKey(t, 3)}, Sources: sources, Variables: variables,
		Decrypt: func(ciphertext []byte) ([]byte, error) { return ciphertext, nil },
	})
	require.NoError(t, err)
	return inst
}

func vhtlcVector(t *testing.T) vhtlcVec {
	t.Helper()
	var v vhtlcVec
	require.NoError(t, json.Unmarshal(fixture(t, "vhtlc_vector.json"), &v))
	return v
}

func instantiateNonInteractiveClaim(
	t *testing.T, v vhtlcVec, leaves []string, sources ...*model.Source,
) (*Instance, error) {
	t.Helper()
	return instantiateClaimUnder(
		t, v, leaves, claimTerms(t, v, v.ReceiverProgram, 1000), sources...,
	)
}

func instantiateClaimUnder(
	t *testing.T, v vhtlcVec, leaves []string, terms []byte, sources ...*model.Source,
) (*Instance, error) {
	t.Helper()
	tree, err := txutils.TapTree(leaves).Encode()
	require.NoError(t, err)
	operator, err := btcec.ParsePubKey(unhex(t, v.Operator))
	require.NoError(t, err)
	return parseFixture(t, "claim.json").Instantiate(model.Context{
		Keys: model.Keys{Operator: operator, Emulator: testKey(t, 3)},
		Variables: map[string][]byte{
			"taptree": tree, "receiver_program": unhex(t, v.ReceiverProgram), "terms": terms,
		},
		Decrypt: func(ciphertext []byte) ([]byte, error) { return ciphertext, nil },
		Sources: sources,
	})
}

func claimTerms(t *testing.T, v vhtlcVec, program string, least int64) []byte {
	t.Helper()
	return slices.Concat(unhex(t, v.Preimage), unhex(t, program), asm.ScriptNum(least))
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	require.NoError(t, err)
	return b
}

// nonInteractiveClaimCovenant is covclaimd's EnforcePayTo with the program as a asm.Placeholder.
var nonInteractiveClaimCovenant = []string{
	"OP_PUSHCURRENTINPUTINDEX", "OP_DUP", "OP_INSPECTOUTPUTSCRIPTPUBKEY", "1", "OP_EQUALVERIFY",
	"<p>", "OP_EQUALVERIFY", "OP_INSPECTOUTPUTVALUE", "OP_PUSHCURRENTINPUTINDEX",
	"OP_INSPECTINPUTVALUE", "OP_GREATERTHANOREQUAL",
}
