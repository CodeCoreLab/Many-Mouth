package buddy

import (
	"encoding/json"
	"testing"
)

func TestOpenAIUsageParsesCreditAndOfficialCacheFields(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		wantCached int
	}{
		{
			name:       "prompt_cache_hit_tokens",
			raw:        `{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"credit":1.25,"prompt_cache_hit_tokens":60}`,
			wantCached: 60,
		},
		{
			name:       "cache_read_input_tokens",
			raw:        `{"prompt_tokens":100,"completion_tokens":20,"credit":0.5,"cache_read_input_tokens":55}`,
			wantCached: 55,
		},
		{
			name:       "inputTokensDetails array",
			raw:        `{"prompt_tokens":100,"completion_tokens":20,"credit":0.25,"inputTokensDetails":[{"cached_tokens":30},{"cached_tokens":20}]}`,
			wantCached: 50,
		},
		{
			name:       "inputTokensDetails object",
			raw:        `{"prompt_tokens":100,"completion_tokens":20,"credit":0.1,"inputTokensDetails":{"cached_tokens":40}}`,
			wantCached: 40,
		},
		{
			name:       "prompt_tokens_details",
			raw:        `{"prompt_tokens":100,"completion_tokens":20,"credit":0.2,"prompt_tokens_details":{"cached_tokens":35}}`,
			wantCached: 35,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var usage openAIUsage
			if err := json.Unmarshal([]byte(tc.raw), &usage); err != nil {
				t.Fatalf("unmarshal usage: %v", err)
			}
			got := usage.toModel()
			if got == nil {
				t.Fatal("toModel returned nil")
			}
			if got.CachedTokens != tc.wantCached {
				t.Fatalf("cached tokens = %d, want %d", got.CachedTokens, tc.wantCached)
			}
			if got.Credits == nil {
				t.Fatal("credit was not parsed")
			}
		})
	}
}
