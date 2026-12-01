package delegation

import (
	"slices"
	"testing"
	"time"

	arklib "github.com/arkade-os/arkd/pkg/ark-lib"
	"github.com/stretchr/testify/require"
)

func TestOwner(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	locktime := now.Add(2 * time.Hour)
	refund, claim := Claim{DelegationID: 3}, Claim{DelegationID: 5}
	for _, tc := range []struct {
		name        string
		claims      []Claim
		dueLater    map[int64]time.Time
		unspendable []int64
		want        int64
	}{
		{name: "one", claims: []Claim{{DelegationID: 4}}, want: 4},
		{
			name: "oldest public", want: 3,
			claims: []Claim{{DelegationID: 9}, {DelegationID: 3}, {DelegationID: 5}},
		},
		{
			name: "spawned over public", want: 8,
			claims: []Claim{{DelegationID: 1}, {DelegationID: 8, Spawned: true}},
		},
		{
			name: "oldest spawned", want: 6,
			claims: []Claim{
				{DelegationID: 7, Spawned: true}, {DelegationID: 6, Spawned: true},
				{DelegationID: 1},
			},
		},
		{
			name: "order does not matter", want: 8,
			claims: []Claim{{DelegationID: 8, Spawned: true}, {DelegationID: 1}},
		},
		{
			name: "spawned younger public", want: 3,
			claims: []Claim{{DelegationID: 2}, {DelegationID: 3, Spawned: true}, {DelegationID: 1}},
		},
		{
			name: "a claim registered after the refund", claims: []Claim{refund, claim}, want: 5,
			dueLater: map[int64]time.Time{3: locktime}, unspendable: []int64{3},
		},
		{
			name: "a claim due before the refund's locktime", want: 5,
			claims: []Claim{refund, claim}, dueLater: map[int64]time.Time{3: locktime},
		},
		{
			name: "past the locktime, a claim retrying later", want: 3,
			claims:   []Claim{refund, claim},
			dueLater: map[int64]time.Time{3: locktime, 5: locktime.Add(time.Second)},
		},
		{
			name: "a claim that never can", claims: []Claim{refund, claim}, want: 3,
			dueLater:    map[int64]time.Time{3: locktime, 5: locktime.Add(time.Hour)},
			unspendable: []int64{3, 5},
		},
		{
			name: "due first over spawned", want: 2,
			claims:   []Claim{{DelegationID: 1, Spawned: true}, {DelegationID: 2}},
			dueLater: map[int64]time.Time{1: now.Add(time.Minute)},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			due := func(c Claim) (time.Time, bool) {
				at, ok := tc.dueLater[c.DelegationID]
				if !ok {
					at = now
				}
				return at, !slices.Contains(tc.unspendable, c.DelegationID)
			}
			require.Equal(t, tc.want, Watched{Claims: tc.claims}.Owner(due).DelegationID)
		})
	}
}

func TestFinal(t *testing.T) {
	mtp := arklib.AbsoluteLocktime(1_800_000_000)
	tip := Tip{Height: 110, MedianTime: time.Unix(int64(mtp), 0)}
	for _, tc := range []struct {
		name     string
		locktime arklib.AbsoluteLocktime
		want     bool
	}{
		{name: "none", locktime: 0, want: true},
		{name: "the tip's height", locktime: 110, want: true},
		{name: "the next block's height", locktime: 111},
		{name: "a time before the median", locktime: mtp - 1, want: true},
		{name: "the median time", locktime: mtp},
		{name: "a time after the median", locktime: mtp + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tip.Final(tc.locktime))
		})
	}
}

func TestConfirmationsAreZeroInMempoolAndCountInclusiveFromTipHeight(t *testing.T) {
	tip := Tip{Height: 110}
	require.Equal(t, 0, tip.Confirmations(0), "mempool")
	require.Equal(t, 1, tip.Confirmations(110))
	require.Equal(t, 11, tip.Confirmations(100))
	require.Equal(t, 0, tip.Confirmations(111), "a height above the tip")
}
