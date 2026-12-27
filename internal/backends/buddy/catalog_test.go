package buddy

import (
	"context"
	"reflect"
	"testing"

	"github.com/many-mouth/many-mouth/internal/core/model"
)

func TestCatalogReasoningLevels(t *testing.T) {
	cases := map[string]struct {
		levels []string
		def    string
	}{
		"fast-model":      {[]string{"minimal", "low", "medium", "high", "xhigh", "max"}, "medium"},
		"mimo-v2.6-pro":   {[]string{"minimal", "low", "medium", "high", "xhigh", "max"}, "high"},
		"glm-5.3-flash":   {[]string{"low", "high", "max"}, "high"},
		"space-bunny":     {[]string{"low", "medium", "high", "xhigh", "max"}, "max"},
		"qwen4-max":       {[]string{"low", "high", "xhigh"}, "high"},
		"deepseek-v4-pro": {[]string{"high", "xhigh"}, "high"},
		"hy4std":          {[]string{"high"}, "high"},
	}
	for id, want := range cases {
		m := builtinModels[id].toModel()
		if !reflect.DeepEqual(m.ReasoningLevels, want.levels) || m.DefaultReasoningLevel != want.def {
			t.Fatalf("%s reasoning = %v / %q, want %v / %q", id, m.ReasoningLevels, m.DefaultReasoningLevel, want.levels, want.def)
		}
	}
	// 选择器里的每个模型都标注了推理档位，模型页不应再出现空档位。
	for _, m := range mergeCatalog(nil) {
		if len(m.ReasoningLevels) == 0 || m.DefaultReasoningLevel == "" {
			t.Fatalf("%s is missing reasoning levels: %+v", m.ID, m)
		}
	}
	// 没有原生账号、也没有配置中转时不展示内置目录。
	models, err := New(nil, nil).Models(context.Background())
	if err != nil {
		t.Fatalf("Models error: %v", err)
	}
	if len(models) != 0 {
		t.Fatalf("want no models without accounts or relay, got %d", len(models))
	}
}

func TestReasoningEffortFor(t *testing.T) {
	cases := []struct{ modelName, requested, want string }{
		// 高于模型支持范围时取不高于它的最近一档，与官方客户端一致。
		{"glm-5.3-flash", "xhigh", "high"},
		{"glm-5.3-flash", "max", "max"},
		{"glm-5.3-flash", "medium", "low"},
		{"hy4std", "low", "high"},
		// 其他后端的档位写法换算成官方档位。
		{"fast-model", "extra_high", "xhigh"},
		{"fast-model", "light", "low"},
		{"fast-model", "HIGH", "high"},
		// 不传或无法识别的值不发给上游；手填的模型不收敛。
		{"fast-model", "", ""},
		{"fast-model", "none", ""},
		{"custom-model", "ultra", "max"},
		{"custom-model", "", ""},
	}
	for _, tc := range cases {
		if got := reasoningEffortFor(tc.modelName, tc.requested); got != tc.want {
			t.Fatalf("reasoningEffortFor(%q, %q) = %q, want %q", tc.modelName, tc.requested, got, tc.want)
		}
	}
}

func TestBuildRequestBodyClampsReasoningEffort(t *testing.T) {
	p := New(nil, nil).(*Provider)
	body, err := p.buildRequestBody(&model.ChatRequest{Model: "glm-5.3-flash", ReasoningEffort: "xhigh"}, false, "")
	if err != nil {
		t.Fatalf("build request body: %v", err)
	}
	if body.ReasoningEffort != "high" {
		t.Fatalf("reasoning_effort sent upstream = %q, want high", body.ReasoningEffort)
	}
}
