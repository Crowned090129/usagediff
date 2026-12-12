package usagediff

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Sample data is SYNTHETIC. Customers, traffic and prices are invented so the
// tool can be tried without real data; the prices are not any provider's.
var samplePrices = map[string]Price{
	"gpt-4o-mini":       {InputPerMTok: 0.15, OutputPerMTok: 0.60},
	"gpt-4.1":           {InputPerMTok: 2.00, OutputPerMTok: 8.00},
	"claude-sonnet-4-5": {InputPerMTok: 3.00, OutputPerMTok: 15.00},
}

// SampleTruth records what was injected, so tests can check the tool finds it.
type SampleTruth struct {
	Start             time.Time
	Days              int
	UnloggedModel     string
	UnloggedFromDay   int // 0-based
	BillOnlyModel     string
	BillOnlyDay       int
	SpikeDay          int
	SpikeCustomer     string
	DuplicateIDs      int
	CustomerCount     int
	CacheReadOnClaude bool
	UnloggedTokens    int64 // tokens the provider bills that the logs never show
	UnloggedCost      Micro // their cost at the sample prices
}

type sampleReq struct {
	day             int
	at              time.Time
	model, id       string
	in, out, cached int64
	customer, feat  string
	logged          bool
}

// GenerateSample writes synthetic exports and logs into dir.
func GenerateSample(dir string) (SampleTruth, error) {
	files, tr := SampleFiles()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return tr, err
	}
	for _, name := range sortedKeys(files) {
		if err := os.WriteFile(filepath.Join(dir, name), files[name], 0o644); err != nil {
			return tr, err
		}
	}
	return tr, nil
}

// SampleFiles returns the synthetic files in memory (file name -> contents).
func SampleFiles() (map[string][]byte, SampleTruth) {
	out := map[string][]byte{}
	tr := SampleTruth{
		Start: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), Days: 14,
		UnloggedModel: "claude-sonnet-4-5", UnloggedFromDay: 7,
		BillOnlyModel: "gpt-4.1", BillOnlyDay: 4,
		SpikeDay: 10, SpikeCustomer: "cust_007",
		DuplicateIDs: 40, CustomerCount: 12, CacheReadOnClaude: true,
	}
	rng := rand.New(rand.NewSource(42))
	feats := []string{"chat", "summarize", "search", "extract"}
	var reqs []sampleReq
	n := 0
	for d := 0; d < tr.Days; d++ {
		perDay := 300 + rng.Intn(60)
		for i := 0; i < perDay; i++ {
			c := fmt.Sprintf("cust_%03d", 1+int(rng.ExpFloat64()*3)%tr.CustomerCount)
			reqs = append(reqs, mkReq(rng, &n, tr, d, c, feats[rng.Intn(len(feats))], true))
		}
		if d == tr.SpikeDay { // one customer's runaway loop, fully logged
			for i := 0; i < 1500; i++ {
				reqs = append(reqs, mkReq(rng, &n, tr, d, tr.SpikeCustomer, "chat", true))
			}
		}
		if d >= tr.UnloggedFromDay { // a background worker that never logs
			for i := 0; i < 70; i++ {
				r := mkReq(rng, &n, tr, d, "", "", false)
				r.model = tr.UnloggedModel
				reqs = append(reqs, r)
			}
		}
		if d == tr.BillOnlyDay { // a one-off batch job on a model nobody logs
			for i := 0; i < 25; i++ {
				r := mkReq(rng, &n, tr, d, "", "", false)
				r.model, r.in, r.out = tr.BillOnlyModel, 40000, 4000
				reqs = append(reqs, r)
			}
		}
	}
	// ---- logs.jsonl: mix of flat lines and raw API response objects ----
	var lines []string
	var logged []sampleReq
	for _, r := range reqs {
		if r.logged {
			logged = append(logged, r)
		} else {
			tr.UnloggedTokens += r.in + r.out
			tr.UnloggedCost += samplePrices[r.model].cost(r.in, r.out)
		}
	}
	for i, r := range logged {
		var v map[string]any
		switch {
		case strings.HasPrefix(r.model, "claude"):
			// Anthropic Messages response shape: input_tokens excludes cache reads.
			v = map[string]any{
				"ts": r.at.Format(time.RFC3339), "customer": r.customer, "feature": r.feat,
				"response": map[string]any{"id": r.id, "type": "message", "model": "claude-sonnet-4-5-20250929",
					"usage": map[string]any{"input_tokens": r.in - r.cached, "output_tokens": r.out,
						"cache_creation_input_tokens": 0, "cache_read_input_tokens": r.cached}},
			}
		case i%2 == 0:
			// OpenAI Chat Completions response shape.
			v = map[string]any{
				"metadata": map[string]any{"customer": r.customer, "feature": r.feat},
				"response": map[string]any{"id": r.id, "object": "chat.completion", "created": r.at.Unix(), "model": "gpt-4o-mini-2024-07-18",
					"usage": map[string]any{"prompt_tokens": r.in, "completion_tokens": r.out, "total_tokens": r.in + r.out,
						"prompt_tokens_details": map[string]any{"cached_tokens": r.cached}}},
			}
		default:
			// A flat application log line.
			v = map[string]any{"ts": r.at.Format(time.RFC3339), "request_id": r.id, "model": "gpt-4o-mini",
				"input_tokens": r.in, "output_tokens": r.out, "customer": r.customer, "feature": r.feat}
		}
		b, _ := json.Marshal(v)
		lines = append(lines, string(b))
	}
	// duplicate log lines (a retry wrapper that logs every attempt)
	for i := 0; i < tr.DuplicateIDs; i++ {
		lines = append(lines, lines[(i*37)%len(lines)])
	}
	out["logs.jsonl"] = []byte(strings.Join(lines, "\n") + "\n")

	// ---- provider exports, built from ALL requests (logged or not) ----
	type agg struct{ in, out, cached, n int64 }
	by := map[string]map[int]*agg{}
	for _, r := range reqs {
		if by[r.model] == nil {
			by[r.model] = map[int]*agg{}
		}
		a := by[r.model][r.day]
		if a == nil {
			a = &agg{}
			by[r.model][r.day] = a
		}
		a.in += r.in
		a.out += r.out
		a.cached += r.cached
		a.n++
	}
	var oaUsage, oaCost, anUsage, anCost []any
	for d := 0; d < tr.Days; d++ {
		st := tr.Start.AddDate(0, 0, d)
		var ou, oc, au, ac []any
		for _, model := range sortedKeys(by) {
			a := by[model][d]
			if a == nil {
				continue
			}
			p := samplePrices[model]
			inCost := float64(a.in) * p.InputPerMTok / 1e6
			outCost := float64(a.out) * p.OutputPerMTok / 1e6
			if strings.HasPrefix(model, "claude") {
				au = append(au, map[string]any{
					"uncached_input_tokens":   a.in - a.cached,
					"cache_creation":          map[string]any{"ephemeral_1h_input_tokens": 0, "ephemeral_5m_input_tokens": 0},
					"cache_read_input_tokens": a.cached, "output_tokens": a.out,
					"model": "claude-sonnet-4-5-20250929", "workspace_id": nil, "service_tier": "standard"})
				// cost_report amounts are decimal strings in CENTS
				ac = append(ac,
					map[string]any{"amount": fmt.Sprintf("%.5f", inCost*100), "currency": "USD", "cost_type": "tokens",
						"model": "claude-sonnet-4-5-20250929", "token_type": "uncached_input_tokens", "description": "Input Tokens"},
					map[string]any{"amount": fmt.Sprintf("%.5f", outCost*100), "currency": "USD", "cost_type": "tokens",
						"model": "claude-sonnet-4-5-20250929", "token_type": "output_tokens", "description": "Output Tokens"})
			} else {
				raw := map[string]string{"gpt-4o-mini": "gpt-4o-mini-2024-07-18", "gpt-4.1": "gpt-4.1-2025-04-14"}[model]
				ou = append(ou, map[string]any{"object": "organization.usage.completions.result",
					"input_tokens": a.in, "input_cached_tokens": a.cached, "output_tokens": a.out,
					"num_model_requests": a.n, "model": raw, "project_id": nil})
				oc = append(oc,
					map[string]any{"object": "organization.costs.result", "amount": map[string]any{"value": round6(inCost), "currency": "usd"},
						"line_item": raw + ", input_tokens", "project_id": nil},
					map[string]any{"object": "organization.costs.result", "amount": map[string]any{"value": round6(outCost), "currency": "usd"},
						"line_item": raw + ", output_tokens", "project_id": nil})
			}
		}
		oaUsage = append(oaUsage, map[string]any{"object": "bucket", "start_time": st.Unix(), "end_time": st.AddDate(0, 0, 1).Unix(), "results": ou})
		oaCost = append(oaCost, map[string]any{"object": "bucket", "start_time": st.Unix(), "end_time": st.AddDate(0, 0, 1).Unix(), "results": oc})
		anUsage = append(anUsage, map[string]any{"starting_at": st.Format(time.RFC3339), "ending_at": st.AddDate(0, 0, 1).Format(time.RFC3339), "results": au})
		anCost = append(anCost, map[string]any{"starting_at": st.Format(time.RFC3339), "ending_at": st.AddDate(0, 0, 1).Format(time.RFC3339), "results": ac})
	}
	files := map[string]any{
		"openai-usage.json":    map[string]any{"object": "page", "data": oaUsage, "has_more": false, "next_page": nil},
		"openai-costs.json":    map[string]any{"object": "page", "data": oaCost, "has_more": false, "next_page": nil},
		"anthropic-usage.json": map[string]any{"data": anUsage, "has_more": false, "next_page": nil},
		"anthropic-cost.json":  map[string]any{"data": anCost, "has_more": false, "next_page": nil},
	}
	for name, v := range files {
		b, _ := json.MarshalIndent(v, "", " ")
		out[name] = b
	}
	readme := "SYNTHETIC SAMPLE DATA. Customers, traffic and prices are invented.\n" +
		"Injected problems: an unlogged worker on " + tr.UnloggedModel + " from day 8, a one-off " + tr.BillOnlyModel +
		" batch job on day 5 that nobody logs, a runaway customer (" + tr.SpikeCustomer + ") on day 11, and 40 duplicated log lines.\n"
	out["README.txt"] = []byte(readme)
	return out, tr
}

func mkReq(rng *rand.Rand, n *int, tr SampleTruth, d int, cust, feat string, logged bool) sampleReq {
	*n++
	model := "gpt-4o-mini"
	if rng.Intn(3) == 0 {
		model = "claude-sonnet-4-5"
	}
	in := int64(500 + rng.Intn(3500))
	r := sampleReq{
		day: d, at: tr.Start.AddDate(0, 0, d).Add(time.Duration(rng.Intn(86400)) * time.Second),
		model: model, id: fmt.Sprintf("req_%07d", *n), in: in, out: int64(100 + rng.Intn(900)),
		customer: cust, feat: feat, logged: logged,
	}
	if rng.Intn(4) == 0 {
		r.cached = in / 2
	}
	return r
}

func round6(f float64) float64 { return float64(int64(f*1e6+0.5)) / 1e6 }

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
