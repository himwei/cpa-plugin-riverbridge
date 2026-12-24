package bridge

import (
	"testing"
)

func TestFillUsageComputesGenerationSpeed(t *testing.T) {
	e := logEntry{FirstByteMs: 500, Millis: 1500}
	e.fillUsage(&Usage{PromptTokens: 1000, CachedTokens: 900, CompletionTokens: 200, TotalTokens: 1200})
	if e.TokensPerSecond != 200 {
		t.Fatalf("tokens per second = %v, want 200", e.TokensPerSecond)
	}
	if e.CachedTokens != 900 || e.PromptTokens != 1000 {
		t.Fatalf("token counters not copied: %+v", e)
	}
}

func TestFillUsageSkipsSpeedWithoutWindow(t *testing.T) {
	// One round trip with no gap between first byte and completion has no
	// meaningful generation window, so speed must stay unset rather than
	// divide by zero or report an invented number.
	e := logEntry{FirstByteMs: 800, Millis: 800}
	e.fillUsage(&Usage{CompletionTokens: 50})
	if e.TokensPerSecond != 0 {
		t.Fatalf("tokens per second = %v, want 0", e.TokensPerSecond)
	}
}

func TestSummariseLogsIgnoresEvents(t *testing.T) {
	got := summariseLogs([]logEntry{
		{Kind: KindRequest, Status: 200, Millis: 1000, FirstByteMs: 400, TokensPerSecond: 100,
			PromptTokens: 1000, CachedTokens: 500, CompletionTokens: 200, TotalTokens: 1200, CostUSD: 0.001},
		{Kind: KindRequest, Status: 500, Level: "error", Millis: 200, FirstByteMs: 200, PromptTokens: 0},
		{Kind: KindEvent, Level: "info", Detail: "settings saved"},
	})
	if got.Requests != 2 || got.Failures != 1 {
		t.Fatalf("requests/failures = %d/%d, want 2/1", got.Requests, got.Failures)
	}
	if got.CacheHitRate != 50 {
		t.Fatalf("cache hit rate = %v, want 50", got.CacheHitRate)
	}
	if got.AvgFirstByteMs != 300 {
		t.Fatalf("avg first byte = %v, want 300", got.AvgFirstByteMs)
	}
	if got.TotalTokens != 1200 {
		t.Fatalf("total tokens = %v, want 1200 (event rows must not add any)", got.TotalTokens)
	}
}

func TestPricingViewCarriesPublishedRates(t *testing.T) {
	p := viewOf("deepseek-ai/DeepSeek-V4.1-Flash-1017")
	if p.InputUSDPerMillion != 0.12 || p.CachedUSDPerMillion != 0.0024 || p.OutputUSDPerMillion != 0.48 {
		t.Fatalf("unexpected pricing view: %+v", p)
	}
	// Newly added published inference models must have real rates and limits.
	cases := []struct {
		upstream                  string
		in, cached, out           float64
		contextLen, maxOutputLen  int
	}{
		{"deepseek-ai/DeepSeek-V4.1-Flash-1214", 0.12, 0.0024, 0.48, 1048576, 393216},
		{"GLM-5.3", 1.12, 0.13, 3.52, 1048576, 131072},
		{"moonshotai/Kimi-K3.1-Pro", 2.0, 0.2, 10.0, 1048576, 1048575},
		{"Qwen/Qwen4-35B-A3B-FP8", 0.06, 0.003, 0.36, 262144, 0},
		{"nvidia/NVIDIA-Nemotron-3.5-Super-VL-120B-A12B-NVFP4", 0.15, 0.02, 0.45, 1048576, 1048575},
	}
	for _, tc := range cases {
		got, ok := lookupStaticPrice(tc.upstream)
		if !ok {
			t.Fatalf("missing static price for %s", tc.upstream)
		}
		if got.Input != tc.in || got.Cached != tc.cached || got.Output != tc.out ||
			got.Context != tc.contextLen || got.MaxOutput != tc.maxOutputLen {
			t.Fatalf("unexpected static price for %s: %+v", tc.upstream, got)
		}
	}
	if unknown := viewOf("nobody/unknown-model"); unknown.InputUSDPerMillion != 0 {
		t.Fatalf("unknown model must not invent a rate: %+v", unknown)
	}
}

func TestApplyPricingPayloadUpdatesOverlayAndPreservesLimits(t *testing.T) {
	t.Cleanup(func() {
		dynamicPricesMu.Lock()
		dynamicPrices = map[string]price{}
		dynamicPricesMu.Unlock()
	})
	body := []byte(`{"inference":[
		{"model":"GLM-5.3","input":1.5,"cached_input":0.2,"output":4.0},
		{"model":"vendor/Brand-New-Model","input":0.25,"cached_input":0.05,"output":1.25}
	]}`)
	n, err := applyPricingPayload(body)
	if err != nil {
		t.Fatalf("applyPricingPayload failed: %v", err)
	}
	if n != 2 {
		t.Fatalf("updated count = %d, want 2", n)
	}
	glm, ok := lookupPrice("glm-5.3")
	if !ok || glm.Input != 1.5 || glm.Cached != 0.2 || glm.Output != 4.0 || glm.Context != 1048576 || glm.MaxOutput != 131072 {
		t.Fatalf("unexpected live-synced GLM-5.3 entry: %+v (ok=%v)", glm, ok)
	}
	if got := viewOf("vendor/Brand-New-Model"); got.InputUSDPerMillion != 0.25 || got.OutputUSDPerMillion != 1.25 {
		t.Fatalf("unexpected live-synced brand-new model view: %+v", got)
	}
	if upstream, ok := resolveUpstream("river-brand-new-model"); !ok || upstream != "vendor/Brand-New-Model" {
		t.Fatalf("resolveUpstream failed for live-synced model: %q (ok=%v)", upstream, ok)
	}
	// Static fallback must still work for models absent from the overlay.
	if ds, ok := lookupPrice("deepseek-ai/DeepSeek-V4.1-Flash-1214"); !ok || ds.Input != 0.12 {
		t.Fatalf("expected static fallback for DeepSeek-V4.1-Flash-1214: %+v (ok=%v)", ds, ok)
	}
}
