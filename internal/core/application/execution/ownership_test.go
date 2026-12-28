package execution

import (
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/arkade-os/emulator/pkg/arkade"
	"github.com/arkade-os/executor/internal/core/domain/delegation"
	"github.com/arkade-os/executor/pkg/template"
	"github.com/arkade-os/executor/pkg/template/artifact"
	"github.com/arkade-os/executor/templates"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/stretchr/testify/require"
)

func TestDueAt(t *testing.T) {
	owner, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	inst := instance(t, templates.EmulatorTemplates["renew.json"], map[string]string{
		"owner":          hex.EncodeToString(owner.PubKey().SerializeCompressed()),
		"exit_delay":     scriptNum(1<<22 | 1),
		"renewal_window": scriptNum(1024),
		"max_fee":        scriptNum(1000),
	})
	c := delegation.Coin{
		Outpoint: strings.Repeat("ab", 32) + ":1", Amount: 1000, CreatedAt: now,
		ExpiresAt: now.Add(time.Hour),
	}

	t.Run("the renewal window before the expiry", func(t *testing.T) {
		require.Equal(t, c.ExpiresAt.Add(-1024*time.Second), dueAt(inst, c, now))
	})

	t.Run("a short life halves the lead", func(t *testing.T) {
		c.ExpiresAt = now.Add(10 * time.Minute)
		require.Equal(t, now.Add(5*time.Minute), dueAt(inst, c, now))
	})

	t.Run("without an expiry the schedule cannot be placed: an hour from now", func(t *testing.T) {
		c.ExpiresAt = time.Time{}
		require.Equal(t, now.Add(time.Hour), dueAt(inst, c, now))
	})

	t.Run("no schedule: due at creation, or now when unknown", func(t *testing.T) {
		plain := instance(t, fixture(t, "minimal.json"), nil)
		c = delegation.Coin{Outpoint: "bad outpoint", Amount: 1, CreatedAt: now.Add(-time.Minute)}
		require.Equal(t, c.CreatedAt, dueAt(plain, c, now))
		c.CreatedAt = time.Time{}
		require.Equal(t, now, dueAt(plain, c, now))
	})

	t.Run("onchain waits for confirmations", func(t *testing.T) {
		owner, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		inst := instance(t, templates.EmulatorTemplates["board.json"], map[string]string{
			"owner":               hex.EncodeToString(owner.PubKey().SerializeCompressed()),
			"boarding_exit_delay": scriptNum(1<<22 | 2),
			"exit_delay":          scriptNum(1<<22 | 1),
			"renewal_window":      scriptNum(1024),
			"max_fee":             scriptNum(1000),
		})
		c := delegation.Coin{
			Outpoint: strings.Repeat("ab", 32) + ":0", Amount: 1000,
			CreatedAt: now.Add(-time.Minute), Onchain: true,
		}
		require.Equal(t, now.Add(time.Hour), dueAt(inst, c, now), "unconfirmed")
		require.True(t, early(inst, []delegation.Coin{c}, now), "its hour over, it still waits")
		c.Confirmations = 1
		require.Equal(t, c.CreatedAt, dueAt(inst, c, now))
		require.False(t, early(inst, []delegation.Coin{c}, now))
	})
}

func TestFollowChanges(t *testing.T) {
	const id = 1
	ours, theirs := delegation.Claim{DelegationID: id}, delegation.Claim{DelegationID: 2}
	onchain := func(w delegation.Watched) delegation.Watched {
		w.Onchain = true
		return w
	}
	inputs := []delegation.Input{
		{Script: "cc"}, {Script: "aa"}, {Script: "bb", Onchain: true}, {Onchain: true}, {},
	}
	for _, tc := range []struct {
		name        string
		status      string
		inputs      []delegation.Input
		watched     []delegation.Watched
		onchain     bool
		add, remove []string
	}{
		{
			name: "sole claims are added, sorted", status: delegation.StatusActive,
			watched: []delegation.Watched{watched("cc", ours), watched("aa", ours)},
			add:     []string{"aa", "cc"},
		},
		{
			name: "a shared claim is watched already", status: delegation.StatusActive,
			watched: []delegation.Watched{
				watched("aa", ours, theirs), watched("cc", theirs, ours),
			},
		},
		{name: "an active delegation without a claim", status: delegation.StatusActive},
		{
			name: "cancelled with nobody else claiming", status: delegation.StatusCancelled,
			remove: []string{"aa", "cc"},
		},
		{
			name: "cancelled with another claimant", status: delegation.StatusCancelled,
			watched: []delegation.Watched{watched("aa", theirs)}, remove: []string{"cc"},
		},
		{
			name: "expired with another claimant", status: delegation.StatusExpired,
			watched: []delegation.Watched{watched("aa", theirs), watched("cc", theirs)},
		},
		{
			name: "onchain sole claim", status: delegation.StatusActive,
			watched: []delegation.Watched{onchain(watched("bb", ours)), watched("aa", ours)},
			onchain: true, add: []string{"bb"},
		},
		{
			name: "onchain shared claim", status: delegation.StatusActive,
			watched: []delegation.Watched{onchain(watched("bb", theirs, ours))}, onchain: true,
		},
		{
			name: "onchain cancelled with nobody else claiming", status: delegation.StatusCancelled,
			onchain: true, remove: []string{"bb"},
		},
		{
			name: "onchain cancelled with another claimant", status: delegation.StatusCancelled,
			watched: []delegation.Watched{onchain(watched("bb", theirs))}, onchain: true,
		},
		{
			name:    "a claim on the other kind of the script does not count",
			status:  delegation.StatusActive,
			watched: []delegation.Watched{onchain(watched("aa", ours)), watched("bb", ours)},
		},
		{
			name:    "another kind's claimant does not keep a cancelled script",
			status:  delegation.StatusCancelled,
			watched: []delegation.Watched{watched("bb", theirs)}, onchain: true,
			remove: []string{"bb"},
		},
		{
			name: "a script of two inputs is listed once", status: delegation.StatusActive,
			inputs:  []delegation.Input{{Script: "aa"}, {Script: "aa"}},
			watched: []delegation.Watched{watched("aa", ours)}, add: []string{"aa"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := delegation.Delegation{ID: id, Status: tc.status, Inputs: inputs}
			if tc.inputs != nil {
				d.Inputs = tc.inputs
			}
			add, remove := followChanges(d, tc.watched, tc.onchain)
			require.Equal(t, tc.add, add)
			require.Equal(t, tc.remove, remove)
		})
	}
}

func instance(t *testing.T, doc []byte, variables map[string]string) *template.Instance {
	t.Helper()
	docs := map[string][]byte{}
	for _, a := range templates.EmulatorArtifacts {
		if parsed, err := artifact.Parse(a); err == nil {
			docs[parsed.ID()] = a
		}
	}
	tmpl, err := template.Parse(doc, docs)
	require.NoError(t, err)
	decoded := map[string][]byte{}
	for name, value := range variables {
		raw, err := hex.DecodeString(value)
		require.NoError(t, err)
		decoded[name] = raw
	}
	keys := make([]*btcec.PublicKey, 3)
	for i := range keys {
		k, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		keys[i] = k.PubKey()
	}
	inst, err := tmpl.Instantiate(template.Context{
		Keys:      template.Keys{Operator: keys[0], Emulator: keys[1], BatchCosigner: keys[2]},
		Variables: decoded,
	})
	require.NoError(t, err)
	return inst
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	doc, err := os.ReadFile("../../../../pkg/template/testdata/" + name)
	require.NoError(t, err)
	return doc
}

func scriptNum(n int64) string {
	b, _ := arkade.BigNumFromInt64(n).Bytes()
	return hex.EncodeToString(b)
}
