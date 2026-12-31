package trae

import (
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/backends/trae/upstream"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestAgentChannelResolveAndCreateBody(t *testing.T) {
	catalog := map[string]any{
		"groups": map[string]any{
			"solo": map[string]any{
				"models": []any{
					map[string]any{
						"config_name":     "deepseek-v4.1-flash",
						"display_name":    "DeepSeek V4.1 Flash",
						"functions":       []any{"solo_agent"},
						"provider_models": []any{"deepseek-v4.1-flash__dev", "deepseek-v4.1-flash__max"},
						"config_source":   float64(1),
					},
				},
			},
		},
	}
	resolved := upstream.ResolveModel(catalog, "agent-deepseek-v4.1-flash", false, "")
	if resolved == nil || resolved.Channel != "agent" || resolved.ConfigName != "deepseek-v4.1-flash" {
		t.Fatalf("ResolveModel agent- = %#v", resolved)
	}
	if resolved.RawChatFunction != "solo_agent" {
		t.Fatalf("agent RawChatFunction = %q, want solo_agent", resolved.RawChatFunction)
	}
	if got := nativeWindowType(resolved); got != "Agent" {
		t.Fatalf("nativeWindowType = %q, want Agent", got)
	}
	cfg := &config.Config{IDEVersion: "3.4.46"}
	body := upstream.NativeCreateBody(resolved, cfg, account.DeviceProfile{}, "c1", "hi", nil, "high", nil, "s1")
	if body["function"] != "solo_agent" || body["agent_type"] != "solo_agent" || body["is_solo_mode"] != true {
		t.Fatalf("agent create flags = function %v agent_type %v solo %v", body["function"], body["agent_type"], body["is_solo_mode"])
	}
	if body["model_name"] != "deepseek-v4.1-flash" || body["config_name"] != "deepseek-v4.1-flash" {
		t.Fatalf("agent model fields = %v/%v", body["model_name"], body["config_name"])
	}
	biz, _ := body["biz_context"].(map[string]any)
	if biz["window_type"] != "Agent" {
		t.Fatalf("agent biz_context = %#v", biz)
	}
}
