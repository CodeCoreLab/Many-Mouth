package gateway

import (
	"context"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestPublicModelsReasoningMapping(t *testing.T) {
	cfg := testConfig()
	entry := map[string]any{
		"config_name": "m", "display_name": "M",
		"reasoning": map[string]any{
			"supported": true,
			"levels":    []any{"light", "high", "extra_high"},
			"default":   "extra_high",
		},
	}

	cfg.ReasoningMapping = true
	g := New(cfg, nil, nil, nil)
	out := g.toOpenAIModel(context.Background(), "trae", entry, "ide-m", true, 1, []string{"ide"})
	reasoning := out["reasoning"].(map[string]any)
	efforts := reasoning["supported_efforts"].([]string)
	if len(efforts) != 3 || efforts[0] != "low" || efforts[1] != "high" || efforts[2] != "max" {
		t.Fatalf("mapped efforts = %v, want [low high max]", efforts)
	}
	if def := reasoning["default_effort"]; def != "max" {
		t.Fatalf("mapped default = %v, want max", def)
	}

	cfg.ReasoningMapping = false
	outOff := g.toOpenAIModel(context.Background(), "trae", entry, "ide-m", true, 1, []string{"ide"})
	effortsOff := outOff["reasoning"].(map[string]any)["supported_efforts"].([]string)
	if len(effortsOff) != 3 || effortsOff[0] != "low" || effortsOff[1] != "high" || effortsOff[2] != "xhigh" {
		t.Fatalf("unmapped efforts = %v, want [low high xhigh]", effortsOff)
	}

	m := model.Model{ID: "m", ReasoningLevels: []string{"light", "high", "extra_high"}, DefaultReasoningLevel: "extra_high"}
	relay := openAIModelFromModel("xhx", m, 1, true)
	relayReasoning := relay["reasoning"].(map[string]any)
	relayEfforts := relayReasoning["supported_efforts"].([]string)
	if len(relayEfforts) != 3 || relayEfforts[0] != "low" || relayEfforts[1] != "high" || relayEfforts[2] != "max" {
		t.Fatalf("relay mapped efforts = %v", relayEfforts)
	}
	if relayReasoning["default_effort"] != "max" {
		t.Fatalf("relay mapped default = %v", relayReasoning["default_effort"])
	}
}
