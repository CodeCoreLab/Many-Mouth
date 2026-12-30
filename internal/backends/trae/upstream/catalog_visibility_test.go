package upstream

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/many-mouth/many-mouth/internal/backends/trae/account"
	"github.com/many-mouth/many-mouth/internal/core/config"
)

func TestIDEModelEntryVisibilityFilters(t *testing.T) {
	cases := []struct {
		name string
		raw  map[string]any
		want bool
	}{
		{"plain chat_completion", map[string]any{"usage": "chat_completion", "config_name": "m1"}, true},
		{"explicit visible", map[string]any{"usage": "chat_completion", "config_name": "m1", "is_invisible_to_user": false}, true},
		{"invisible true", map[string]any{"usage": "chat_completion", "config_name": "m1", "is_invisible_to_user": true}, false},
		{"switch false", map[string]any{"usage": "chat_completion", "config_name": "m1", "config_switch": false}, false},
		{"switch true visible", map[string]any{"usage": "chat_completion", "config_name": "m1", "config_switch": true, "is_invisible_to_user": false}, true},
		{"non chat usage", map[string]any{"usage": "summary", "config_name": "m1"}, false},
	}
	for _, tc := range cases {
		if got := ideModelEntry(tc.raw, "solo_agent", "solo") != nil; got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFetchCatalogPreservesUpstreamOrder(t *testing.T) {
	row := func(name string, extra map[string]any) map[string]any {
		m := map[string]any{"usage": "chat_completion", "config_name": name, "display_config": map[string]any{"display_name": name}}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	fc := []any{
		map[string]any{"function": "chat_v3", "config_info_list": []any{
			row("zeta-chat", nil), row("alpha-chat", nil), row("hidden-chat", map[string]any{"is_invisible_to_user": true}),
		}},
		map[string]any{"function": "solo_agent", "config_info_list": []any{
			row("zeta-solo", nil), row("off-solo", map[string]any{"config_switch": false}), row("alpha-solo", nil),
		}},
		map[string]any{"function": "builder_v3", "config_info_list": []any{
			row("alpha-solo", nil), row("beta-builder", nil),
		}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == ideBatchPath {
			_ = json.NewEncoder(w).Encode(map[string]any{"function_configs": fc})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	for i := 0; i < 3; i++ {
		payload := FetchCatalog(context.Background(), Endpoints{ModelGateway: srv.URL}, "tok", "uid", account.DeviceProfile{}, CatalogFetchOptions{
			IncludeIDE: true, Client: srv.Client(), Config: &config.Config{ModelGateway: srv.URL},
		})
		groups, _ := payload["groups"].(map[string]any)
		names := func(key string) []string {
			g, _ := groups[key].(map[string]any)
			items, _ := g["models"].([]*ModelEntry)
			out := make([]string, 0, len(items))
			for _, m := range items {
				out = append(out, m.ConfigName)
			}
			return out
		}
		if got, want := names("ide"), []string{"zeta-chat", "alpha-chat"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("ide order = %v, want %v", got, want)
		}
		if got, want := names("solo"), []string{"zeta-solo", "alpha-solo", "beta-builder"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("solo order = %v, want %v", got, want)
		}
		soloMeta := groups["solo"].(map[string]any)
		if got, want := soloMeta["functions"], []string{"solo_agent", "builder_v3"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("solo functions = %v, want %v", got, want)
		}
	}
}
