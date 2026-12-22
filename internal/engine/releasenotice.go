package engine

// ReleaseNoticeSkip is a recipient of a historical release's notice that
// got none, and why.
type ReleaseNoticeSkip struct {
	Role   string `json:"role"`
	Reason string `json:"reason"`
}
