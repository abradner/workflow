package gitlab

// SetBoundsForTest overrides the page ceiling and the merge-request bound and
// returns a function that restores them.
func SetBoundsForTest(pages, mergeRequests int) (restore func()) {
	p, m := maxPages, maxMergeRequests
	maxPages, maxMergeRequests = pages, mergeRequests
	return func() { maxPages, maxMergeRequests = p, m }
}
