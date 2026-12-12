package rollout

// Gate for Rust #67350: the rollout size histograms carry 1.5, 3 and 5 MiB
// boundaries so large rollouts land in narrow bands instead of one wide 1-4 MiB
// bucket (codex-rs rollout/src/persistence_metrics.rs ROLLOUT_BYTES_BOUNDARIES).

import "testing"

func TestRolloutPersistenceBoundariesIncludeLargeBucketsLikeRust(t *testing.T) {
	const kib = 1024
	const mib = 1024 * kib
	want := []float64{
		1 * kib,
		4 * kib,
		16 * kib,
		64 * kib,
		256 * kib,
		1 * mib,
		1.5 * mib,
		3 * mib,
		4 * mib,
		5 * mib,
		16 * mib,
		64 * mib,
	}
	if !equalFloatSlices(rolloutPersistenceBytesBoundaries, want) {
		t.Fatalf("boundaries = %v, want %v", rolloutPersistenceBytesBoundaries, want)
	}
	for index := 1; index < len(rolloutPersistenceBytesBoundaries); index++ {
		if rolloutPersistenceBytesBoundaries[index] <= rolloutPersistenceBytesBoundaries[index-1] {
			t.Fatalf("boundaries are not strictly increasing at %d: %v", index, rolloutPersistenceBytesBoundaries)
		}
	}
}

// TestRolloutPersistenceLargeSampleUsesNarrowBandLikeRust pins the behaviour the
// new boundaries exist for: a 2 MiB observation now resolves to the 3 MiB band
// rather than the 4 MiB one.
func TestRolloutPersistenceLargeSampleUsesNarrowBandLikeRust(t *testing.T) {
	const mib = 1024 * 1024
	cases := []struct {
		value int
		want  float64
	}{
		{value: mib + mib/2 - 1, want: 1.5 * mib},
		{value: 2 * mib, want: 3 * mib},
		{value: 3*mib + 1, want: 4 * mib},
		{value: 4*mib + 1, want: 5 * mib},
	}
	for _, test := range cases {
		got := float64(0)
		for _, boundary := range rolloutPersistenceBytesBoundaries {
			if float64(test.value) <= boundary {
				got = boundary
				break
			}
		}
		if got != test.want {
			t.Fatalf("bucket for %d bytes = %v, want %v", test.value, got, test.want)
		}
	}
}
