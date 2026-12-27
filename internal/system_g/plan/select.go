package plan

import (
	"math/big"

	"github.com/stackql-labs/omnisdk/internal/system_g/facade"
)

// Choose compares only alternatives within the supplied nonzero estimates.
// Exact integer arithmetic prevents large products from wrapping. Ties retain
// generation order after preferring the smaller working set.
func Choose[T facade.PhysicalCost](plans []T, requests, memory, requestWeight, byteWeight uint64) int {
	if requestWeight == 0 && byteWeight == 0 {
		requestWeight = 1
	}
	var bestScore big.Int
	best := -1
	for i, p := range plans {
		if requests > 0 && p.EstimatedRequests() > requests || memory > 0 && p.EstimatedPeakBytes() > memory {
			continue
		}
		var score, weight, transfer big.Int
		score.Mul(score.SetUint64(p.EstimatedRequests()), weight.SetUint64(requestWeight))
		transfer.Mul(transfer.SetUint64(p.EstimatedTransferBytes()), weight.SetUint64(byteWeight))
		score.Add(&score, &transfer)
		if best < 0 || score.Cmp(&bestScore) < 0 || score.Cmp(&bestScore) == 0 && p.EstimatedPeakBytes() < plans[best].EstimatedPeakBytes() {
			best = i
			bestScore.Set(&score)
		}
	}
	return best
}
