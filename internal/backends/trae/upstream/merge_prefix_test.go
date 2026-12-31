package upstream

import "testing"

func TestResolveModelTraeMergePrefix(t *testing.T) {
	row := func(name, fn string) map[string]any {
		return map[string]any{"config_name": name, "provider_models": []any{name + "__dev"}, "functions": []any{fn}}
	}
	catalog := map[string]any{"groups": map[string]any{
		"ide":  map[string]any{"models": []any{row("both", "chat_v3"), row("only-ide", "chat_v3")}},
		"solo": map[string]any{"models": []any{row("both", "solo_agent"), row("only-solo", "solo_agent")}},
	}}
	r := ResolveModel(catalog, "trae-both", false, "")
	if r == nil || r.Channel != "ide" || r.ConfigName != "both" {
		t.Fatalf("trae-both should route to ide, got %+v", r)
	}
	if r := ResolveModel(catalog, "trae-only-solo", false, ""); r != nil {
		t.Fatalf("trae-only-solo must not fall back to solo, got %+v", r)
	}
	if ResolveModel(catalog, "trae-", false, "") != nil {
		t.Fatal("bare trae- must not resolve")
	}
	if ch, rest := SplitModelPrefix("trae-both"); ch != "" || rest != "trae-both" {
		t.Fatalf("SplitModelPrefix unchanged expected, got %q %q", ch, rest)
	}
	if r := ResolveModel(catalog, "agent-only-solo", false, ""); r == nil || r.Channel != "agent" {
		t.Fatalf("handwritten agent- must still resolve, got %+v", r)
	}
}
