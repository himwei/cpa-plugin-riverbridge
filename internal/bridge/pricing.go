package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// DefaultPricingURL is River's public inference pricing feed.
const DefaultPricingURL = "https://console.river.ai/api/public/pricing"

// price is River's published rate for one model, in USD per million tokens.
// Source: https://console.river.ai/api/public/pricing
// Capabilities: https://docs.river.ai/guides/inference-models.md
type price struct {
	Input  float64
	Cached float64
	Output float64
	// Context and MaxOutput mirror the published capability table when known.
	Context   int
	MaxOutput int
}

// riverPrices is the built-in price and capability table. Unknown models cost
// nothing here; the plugin never invents a rate it cannot justify.
var riverPrices = map[string]price{
	"deepseek-ai/DeepSeek-V4.1-Flash-1214": {
		Input: 0.12, Cached: 0.0024, Output: 0.48,
		Context: 1048576, MaxOutput: 393216,
	},
	"deepseek-ai/DeepSeek-V4.1-Flash-1017": {
		Input: 0.12, Cached: 0.0024, Output: 0.48,
		Context: 1048576, MaxOutput: 393216,
	},
	"deepseek-ai/DeepSeek-V4.1-Flash": {
		Input: 0.12, Cached: 0.0024, Output: 0.48,
		Context: 1048576, MaxOutput: 393216,
	},
	"GLM-5.3": {
		Input: 1.12, Cached: 0.13, Output: 3.52,
		Context: 1048576, MaxOutput: 131072,
	},
	"zai-org/GLM-5.3-Flash": {
		Input: 0.12, Cached: 0.024, Output: 0.4,
		Context: 1048576, MaxOutput: 131072,
	},
	"nvidia/NVIDIA-Nemotron-3.5-Super-VL-120B-A12B-NVFP4": {
		Input: 0.15, Cached: 0.02, Output: 0.45,
		Context: 1048576, MaxOutput: 1048575,
	},
	"moonshotai/Kimi-K3.1-Pro": {
		Input: 2.0, Cached: 0.2, Output: 10.0,
		Context: 1048576, MaxOutput: 1048575,
	},
	"moonshotai/Kimi-K3": {
		Input: 3.0, Cached: 0.3, Output: 15.0,
		Context: 1048576, MaxOutput: 1048575,
	},
	"Qwen/Qwen3.8-27B-FP8": {
		Input: 0.1, Cached: 0.02, Output: 2.0,
		Context: 262144, MaxOutput: 262143,
	},
	"Qwen/Qwen4-35B-A3B-FP8": {
		Input: 0.06, Cached: 0.003, Output: 0.36,
		Context: 262144, MaxOutput: 0,
	},
}

var (
	dynamicPricesMu sync.RWMutex
	dynamicPrices   = map[string]price{}
)

// lookupStaticPrice resolves an upstream id against the built-in table only.
func lookupStaticPrice(upstream string) (price, bool) {
	if p, ok := riverPrices[upstream]; ok {
		return p, true
	}
	lower := strings.ToLower(upstream)
	for k, v := range riverPrices {
		if strings.ToLower(k) == lower {
			return v, true
		}
	}
	return price{}, false
}

// lookupPrice resolves an upstream model id, checking the live-synced overlay
// first and falling back to the built-in table, tolerating case differences.
func lookupPrice(upstream string) (price, bool) {
	dynamicPricesMu.RLock()
	if p, ok := dynamicPrices[upstream]; ok {
		dynamicPricesMu.RUnlock()
		return p, true
	}
	lower := strings.ToLower(upstream)
	for k, v := range dynamicPrices {
		if strings.ToLower(k) == lower {
			dynamicPricesMu.RUnlock()
			return v, true
		}
	}
	dynamicPricesMu.RUnlock()
	return lookupStaticPrice(upstream)
}

// knownUpstreams returns the union of built-in and live-synced upstream ids.
func knownUpstreams() []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(riverPrices))
	for k := range riverPrices {
		seen[k] = true
		out = append(out, k)
	}
	dynamicPricesMu.RLock()
	for k := range dynamicPrices {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	dynamicPricesMu.RUnlock()
	return out
}

// publicPricingResponse matches River's public pricing feed schema.
type publicPricingResponse struct {
	Inference []struct {
		Model       string  `json:"model"`
		Input       float64 `json:"input"`
		CachedInput float64 `json:"cached_input"`
		Output      float64 `json:"output"`
	} `json:"inference"`
}

// applyPricingPayload parses River's /api/public/pricing response and updates
// the in-memory overlay while preserving known context/output limits.
func applyPricingPayload(body []byte) (int, error) {
	var payload publicPricingResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return 0, fmt.Errorf("decode pricing: %w", err)
	}
	if len(payload.Inference) == 0 {
		return 0, fmt.Errorf("pricing response contained no inference entries")
	}
	next := make(map[string]price, len(payload.Inference))
	for _, item := range payload.Inference {
		model := strings.TrimSpace(item.Model)
		if model == "" {
			continue
		}
		p := price{
			Input:  item.Input,
			Cached: item.CachedInput,
			Output: item.Output,
		}
		if base, ok := lookupStaticPrice(model); ok {
			p.Context = base.Context
			p.MaxOutput = base.MaxOutput
		}
		next[model] = p
	}
	if len(next) == 0 {
		return 0, fmt.Errorf("pricing response contained no usable inference models")
	}
	dynamicPricesMu.Lock()
	dynamicPrices = next
	dynamicPricesMu.Unlock()
	return len(next), nil
}

// refreshPricing fetches River's live public inference pricing feed and
// updates the in-memory table. Callers treat failure as non-fatal so model
// refreshes still succeed if the console endpoint is temporarily unreachable.
func (s *Service) refreshPricing() (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, DefaultPricingURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.httpClient().Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("pricing endpoint returned HTTP %d", resp.StatusCode)
	}
	return applyPricingPayload(body)
}

// pricingView is the money and capability block the console shows next to a
// model. It exists so the stored rates are visible instead of only being used
// deep inside the cost calculation: an operator comparing River against another
// provider needs the numbers, not just the final bill.
type pricingView struct {
	InputUSDPerMillion  float64 `json:"input_usd_per_million"`
	CachedUSDPerMillion float64 `json:"cached_usd_per_million"`
	OutputUSDPerMillion float64 `json:"output_usd_per_million"`
}

// viewOf renders the prices for one upstream model. A model River publishes no
// rate for reports zeroes rather than a guess.
func viewOf(upstream string) pricingView {
	p, ok := lookupPrice(upstream)
	if !ok {
		return pricingView{}
	}
	return pricingView{
		InputUSDPerMillion:  p.Input,
		CachedUSDPerMillion: p.Cached,
		OutputUSDPerMillion: p.Output,
	}
}

// priceUsage prices one response for a known upstream model.
func priceUsage(upstream string, u *Usage) float64 {
	if u == nil {
		return 0
	}
	p, ok := lookupPrice(upstream)
	if !ok {
		return 0
	}
	billableInput := u.PromptTokens - u.CachedTokens
	if billableInput < 0 {
		billableInput = 0
	}
	cost := float64(billableInput) / 1e6 * p.Input
	cost += float64(u.CachedTokens) / 1e6 * p.Cached
	cost += float64(u.CompletionTokens) / 1e6 * p.Output
	return cost
}
