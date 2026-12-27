package contract

import (
	"math"
	"testing"
)

func TestGenerationGapUnion(t *testing.T) {
	for _, tc := range []struct {
		last           uint64
		joined         []uint64
		attested, want string
	}{
		{0, nil, "", ""},
		{math.MaxUint64, nil, "", "1-18446744073709551615"},
		{7, []uint64{2, 4, 7}, "", "1,3,5-6"},
		{7, []uint64{2, 4, 7}, "1,3,5-6", ""},
		{7, []uint64{1, 2, 4, 5, 7}, "1,3,5-6", ""},
		{7, []uint64{1, 2, 3, 7}, "2-4", "5-6"},
		{7, []uint64{2, 4, 7}, "1-3,5-8", "1,3,5-6"},
		{7, []uint64{2, 4, 7}, "1-3,5-6,", "1,3,5-6"},
		{7, []uint64{2, 4, 7}, "1-3,3-6", "1,3,5-6"},
		{7, []uint64{2, 4, 7}, "0-7", "1,3,5-6"},
		{7, []uint64{2, 4, 7}, "1-3,6-5", "1,3,5-6"},
	} {
		if got := generationGaps(tc.last, tc.joined, tc.attested); got != tc.want {
			t.Errorf("joined=%v attested=%q missing=%q want=%q", tc.joined, tc.attested, got, tc.want)
		}
	}
}
