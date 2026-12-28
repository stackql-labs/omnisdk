package facade

// PhysicalCost describes an executable alternative before any source is opened.
// The estimates are planning inputs, not runtime counters.
type PhysicalCost interface {
	EstimatedRequests() uint64
	EstimatedPeakBytes() uint64
	EstimatedTransferBytes() uint64
}

// SiteObserver receives additive deltas, possibly concurrently.
type SiteObserver interface {
	ObserveSite(site string, requests, responseBytes, rows uint64)
}
