package kimi

import (
	"testing"

	"github.com/Blackfire-AI/brigada/internal/adapter"
)

// TestProviderRateLimitCode pins kimi-code's provider.rate_limit error
// code (https://github.com/MoonshotAI/kimi-code/blob/main/packages/agent-core-v2/src/features/providerCatalog/catalog/protocol/errors.ts,
// read 2026-12-16: `'provider.rate_limit': { title: 'Provider rate limit',
// retryable: true, action: 'Retry after the provider rate limit resets.' }`).
func TestProviderRateLimitCode(t *testing.T) {
	a := &Adapter{}
	for _, line := range []string{
		"error: failed to run prompt: provider.rate_limit: The engine is currently overloaded, please try again later",
		"error: failed to run prompt: provider.rate_limit: Provider rate limit",
		"error: failed to run prompt: [provider.rate_limit] 429 The engine is currently overloaded, please try again later",
	} {
		for _, stream := range []struct {
			name  string
			parse func([]byte) (adapter.Event, bool)
		}{
			{"broad", a.ParseEvent},
			{"strict", a.ParseErrEvent},
		} {
			ev, ok := stream.parse([]byte(line))
			if !ok || ev.Kind != adapter.EvError || ev.ErrorKind != adapter.ErrLimit {
				t.Errorf("%s: ParseEvent(%q) = %+v, %v; want limit", stream.name, line, ev, ok)
			}
		}
	}
}
