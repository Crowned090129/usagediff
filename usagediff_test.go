package usagediff

import (
	"bytes"
	"go/parser"
	"go/token"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func loadSample(t *testing.T) (SampleTruth, []BillRow, []LogRow) {
	t.Helper()
	dir := t.TempDir()
	tr, err := GenerateSample(dir)
	if err != nil {
		t.Fatal(err)
	}
	var bills []BillRow
	for _, f := range []string{"openai-usage.json", "openai-costs.json", "anthropic-usage.json", "anthropic-cost.json"} {
		rows, _, warn, err := LoadBill(filepath.Join(dir, f), ParseOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(warn) > 0 {
			t.Fatalf("%s: unexpected warnings %v", f, warn)
		}
		bills = append(bills, rows...)
	}
	logs, warn, err := LoadLogs(filepath.Join(dir, "logs.jsonl"), ParseOptions{})
	if err != nil || len(warn) > 0 {
		t.Fatalf("logs: %v %v", err, warn)
	}
	return tr, bills, logs
}

func day(tr SampleTruth, d int) string { return tr.Start.AddDate(0, 0, d).Format("2006-01-02") }

// The tool must find exactly what the sample injected, and nothing else.
func TestSampleFindsInjectedProblems(t *testing.T) {
	tr, bills, logs := loadSample(t)
	r := Reconcile(bills, logs, Options{})

	for _, b := range r.Buckets {
		d := b.Day
		switch {
		case b.Model == tr.BillOnlyModel:
			if d != day(tr, tr.BillOnlyDay) || b.Status != StatusBillOnly {
				t.Errorf("batch job: %s %s status %s", d, b.Model, b.Status)
			}
		case b.Model == tr.UnloggedModel && d >= day(tr, tr.UnloggedFromDay):
			if b.Status != StatusUnlogged {
				t.Errorf("unlogged worker not flagged on %s: %s gap %.1f%%", d, b.Status, b.GapPct)
			}
		default:
			if b.Status != StatusOK {
				t.Errorf("false positive: %s %s %s gap %d", d, b.Model, b.Status, b.GapTokens)
			}
		}
	}
	if r.UntrackedTokens != tr.UnloggedTokens {
		t.Errorf("untracked tokens %d, injected %d", r.UntrackedTokens, tr.UnloggedTokens)
	}
	// Cost is split pro rata from provider cost, so allow rounding error only.
	if diff := math.Abs(float64(r.UntrackedCost - tr.UnloggedCost)); diff > 0.01*float64(tr.UnloggedCost) {
		t.Errorf("untracked cost %v, injected %v", r.UntrackedCost.Usd(), tr.UnloggedCost.Usd())
	}
	if len(r.Duplicates) != tr.DuplicateIDs {
		t.Errorf("duplicates %d, injected %d", len(r.Duplicates), tr.DuplicateIDs)
	}
	if len(r.Spikes) != 1 || r.Spikes[0].Day != day(tr, tr.SpikeDay) {
		t.Errorf("spikes %+v, want one on %s", r.Spikes, day(tr, tr.SpikeDay))
	}
	if len(r.Customers) == 0 || r.Customers[0].Name != tr.SpikeCustomer {
		t.Errorf("top customer %+v, want %s", r.Customers[:1], tr.SpikeCustomer)
	}
	// Attributed + untracked must not exceed the bill (allow per-row rounding).
	if over := r.LoggedCost + r.UntrackedCost - r.BillCost; over > Micro(len(logs)) {
		t.Errorf("attributed %v + untracked %v exceeds bill %v", r.LoggedCost.Usd(), r.UntrackedCost.Usd(), r.BillCost.Usd())
	}
	var sum Micro
	for _, c := range r.Customers {
		sum += c.Cost
	}
	if sum != r.LoggedCost {
		t.Errorf("customer costs sum %d != logged cost %d", sum, r.LoggedCost)
	}
}

// With list prices instead of cost exports, the gap cost must equal the
// injected usage priced at the same list prices exactly.
func TestPriceBasedCost(t *testing.T) {
	tr, bills, logs := loadSample(t)
	var usageOnly []BillRow
	for _, b := range bills {
		if b.HasUsage {
			usageOnly = append(usageOnly, b)
		}
	}
	r := Reconcile(usageOnly, logs, Options{Prices: samplePrices})
	if r.HasCost {
		t.Fatal("usage-only bill reported cost")
	}
	if d := r.UntrackedCost - tr.UnloggedCost; d < -10 || d > 10 {
		t.Errorf("untracked cost %d, want %d", r.UntrackedCost, tr.UnloggedCost)
	}
}

func TestAnthropicCostIsCents(t *testing.T) {
	j := `{"data":[{"starting_at":"2026-11-01T00:00:00Z","ending_at":"2026-11-02T00:00:00Z","results":[
	 {"amount":"123.45","currency":"USD","model":"claude-x-20250101","cost_type":"tokens"},
	 {"amount":"0.00001","currency":"USD","model":null,"cost_type":"web_search"}]}]}`
	rows, f, warn, err := ParseBill([]byte(j), "t", ParseOptions{})
	if err != nil || f != FmtAnthropicCost {
		t.Fatal(err, f)
	}
	if rows[0].Cost != 1_234_500 { // 123.45 cents = $1.2345
		t.Errorf("cost %d micro, want 1234500", rows[0].Cost)
	}
	if rows[0].Model != "claude-x" {
		t.Errorf("model %q", rows[0].Model)
	}
	if len(warn) != 1 || !strings.Contains(warn[0], "group_by[]=description") {
		t.Errorf("missing no-model warning: %v", warn)
	}
}

func TestOpenAICostIsDollarsAndLineItemModel(t *testing.T) {
	j := `{"object":"page","data":[{"object":"bucket","start_time":1793491200,"end_time":1793577600,"results":[
	 {"object":"organization.costs.result","amount":{"value":0.06,"currency":"usd"},"line_item":"gpt-6.2-astra, input_tokens","project_id":null}]}]}`
	rows, f, _, err := ParseBill([]byte(j), "t", ParseOptions{})
	if err != nil || f != FmtOpenAICost {
		t.Fatal(err, f)
	}
	if rows[0].Cost != 60_000 || rows[0].Model != "gpt-6.2-astra" || rows[0].Currency != "USD" {
		t.Errorf("%+v", rows[0])
	}
}

func TestUsageExportsDoNotDoubleCountCache(t *testing.T) {
	oa := `{"data":[{"start_time":1793491200,"results":[{"object":"organization.usage.completions.result",
	  "input_tokens":1000,"input_cached_tokens":400,"input_cache_write_tokens":100,"output_tokens":500,"num_model_requests":5,"model":"gpt-x"}]}]}`
	rows, _, _, err := ParseBill([]byte(oa), "t", ParseOptions{})
	if err != nil || rows[0].Input != 1000 || rows[0].Requests != 5 {
		t.Fatalf("openai: %v %+v", err, rows)
	}
	an := `{"data":[{"starting_at":"2026-11-01T00:00:00Z","results":[{"uncached_input_tokens":1500,
	  "cache_creation":{"ephemeral_1h_input_tokens":10,"ephemeral_5m_input_tokens":20},"cache_read_input_tokens":200,"output_tokens":500,"model":"claude-x"}]}]}`
	rows, _, _, err = ParseBill([]byte(an), "t", ParseOptions{})
	if err != nil || rows[0].Input != 1730 || rows[0].Output != 500 {
		t.Fatalf("anthropic: %v %+v", err, rows)
	}
}

func TestLogShapes(t *testing.T) {
	in := strings.Join([]string{
		// OpenAI chat completion: prompt_tokens already includes cached
		`{"response":{"id":"a","created":1793491200,"model":"gpt-x","usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":60}}},"metadata":{"customer":"c1"}}`,
		// OpenAI Responses API
		`{"ts":"2026-11-01T10:00:00Z","id":"b","model":"gpt-x","usage":{"input_tokens":200,"output_tokens":20,"input_tokens_details":{"cached_tokens":50}},"user_id":"c2"}`,
		// Anthropic Messages: input_tokens excludes cache
		`{"ts":1793491200000,"response":{"id":"c","model":"claude-x-20250101","usage":{"input_tokens":5,"output_tokens":30,"cache_creation_input_tokens":100,"cache_read_input_tokens":300}},"tags":{"tenant":"c3"}}`,
		// flat line
		`{"timestamp":"2026-11-01 12:00:00","request_id":"d","model":"gpt-x","input_tokens":7,"output_tokens":3,"customer_id":"c4","feature":"chat"}`,
		`not json`,
		`{"ts":"2026-11-01T00:00:00Z","model":"gpt-x"}`,
	}, "\n")
	rows, warn, err := ParseLogs(strings.NewReader(in), "t", ParseOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		in, out int64
		cust    string
	}{{100, 10, "c1"}, {200, 20, "c2"}, {405, 30, "c3"}, {7, 3, "c4"}}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows", len(rows))
	}
	for i, w := range want {
		if rows[i].Input != w.in || rows[i].Output != w.out || rows[i].Customer != w.cust || rows[i].Day != "2026-11-01" {
			t.Errorf("row %d: %+v", i, rows[i])
		}
	}
	if rows[2].Provider != "anthropic" || rows[2].Model != "claude-x" || rows[3].Feature != "chat" {
		t.Errorf("inference: %+v %+v", rows[2], rows[3])
	}
	if len(warn) != 1 || !strings.Contains(warn[0], "skipped 2") {
		t.Errorf("warnings %v", warn)
	}
}

func TestLogsCSV(t *testing.T) {
	in := "timestamp,model,input_tokens,output_tokens,customer\n2026-11-01T01:00:00Z,gpt-x,10,5,acme\n"
	rows, _, err := ParseLogs(strings.NewReader(in), "t", ParseOptions{})
	if err != nil || len(rows) != 1 || rows[0].Input != 10 || rows[0].Customer != "acme" {
		t.Fatalf("%v %+v", err, rows)
	}
}

// Double-logging must not cancel out real missing usage.
func TestDuplicatesCannotHideGap(t *testing.T) {
	bills := []BillRow{{Day: "2026-11-01", Model: "m", Input: 20000, HasUsage: true}}
	var logs []LogRow
	for i := 0; i < 10; i++ { // 10 real requests of 1000 = half the bill
		logs = append(logs, LogRow{Day: "2026-11-01", Model: "m", RequestID: strconv.Itoa(i), Input: 1000})
	}
	logs = append(logs, logs...) // each logged twice: naive sum would match the bill
	r := Reconcile(bills, logs, Options{})
	if r.Buckets[0].Status != StatusUnlogged || r.UntrackedTokens != 10000 || len(r.Duplicates) != 10 {
		t.Fatalf("%+v dup=%d", r.Buckets[0], len(r.Duplicates))
	}
}

// Logs covering fewer days than the bill must not create false gaps.
func TestOnlyOverlappingDaysCompared(t *testing.T) {
	bills := []BillRow{
		{Day: "2026-11-01", Model: "m", Input: 5000, HasUsage: true},
		{Day: "2026-11-02", Model: "m", Input: 5000, HasUsage: true},
	}
	logs := []LogRow{{Day: "2026-11-02", Model: "m", Input: 5000}}
	r := Reconcile(bills, logs, Options{})
	if r.UntrackedTokens != 0 || r.OutsideWindow != 1 || len(r.Buckets) != 1 {
		t.Fatalf("%+v", r)
	}
}

func TestToleranceAndOverlogged(t *testing.T) {
	bills := []BillRow{
		{Day: "2026-11-01", Model: "a", Input: 100000, HasUsage: true},
		{Day: "2026-11-01", Model: "b", Input: 100000, HasUsage: true},
	}
	logs := []LogRow{
		{Day: "2026-11-01", Model: "a", Input: 99000}, // 1% gap: ok
		{Day: "2026-11-01", Model: "b", Input: 110000},
		{Day: "2026-11-01", Model: "c", Input: 5000},
	}
	r := Reconcile(bills, logs, Options{})
	got := map[string]string{}
	for _, b := range r.Buckets {
		got[b.Model] = b.Status
	}
	if got["a"] != StatusOK || got["b"] != StatusOverlogged || got["c"] != StatusLogOnly {
		t.Fatal(got)
	}
}

func TestNormalizeModel(t *testing.T) {
	for in, want := range map[string]string{
		"gpt-4o-2024-08-06":          "gpt-4o",
		"claude-sonnet-4-5-20250929": "claude-sonnet-4-5",
		" GPT-4o ":                   "gpt-4o",
		"gpt-4.1":                    "gpt-4.1",
		"o3-mini":                    "o3-mini",
	} {
		if got := NormalizeModel(in, false); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
	if NormalizeModel("gpt-4o-2024-08-06", true) != "gpt-4o-2024-08-06" {
		t.Error("exact mode stripped the date")
	}
}

func TestReportsRender(t *testing.T) {
	_, bills, logs := loadSample(t)
	r := Reconcile(bills, logs, Options{})
	var b bytes.Buffer
	WriteText(&b, r)
	if !strings.Contains(b.String(), "MISSING FROM YOUR LOGS") {
		t.Error("text report lacks headline")
	}
	b.Reset()
	if err := WriteHTML(&b, r); err != nil || !strings.Contains(b.String(), "unlogged") || strings.Contains(b.String(), "<script") {
		t.Errorf("html: %v", err)
	}
	b.Reset()
	if err := WriteJSON(&b, r); err != nil || !strings.Contains(b.String(), `"UntrackedTokens"`) {
		t.Errorf("json: %v", err)
	}
}

// The privacy promise: no package in this module may import networking code.
func TestNoNetworkImports(t *testing.T) {
	fset := token.NewFileSet()
	for _, dir := range []string{".", "cmd/usagediff"} {
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, im := range f.Imports {
				p, _ := strconv.Unquote(im.Path.Value)
				if p == "net" || strings.HasPrefix(p, "net/") || p == "os/exec" || p == "plugin" {
					t.Errorf("%s imports %s", e.Name(), p)
				}
			}
		}
	}
}

// Transitively, too: the built binary must not link socket, HTTP or TLS code.
// (net/url and net/netip are pure parsers and are allowed.)
func TestNoNetworkInBinary(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "./cmd/usagediff").Output()
	if err != nil {
		t.Skip("go list unavailable:", err)
	}
	for _, p := range strings.Fields(string(out)) {
		switch {
		case p == "net", p == "net/http", strings.HasPrefix(p, "net/http/"), p == "crypto/tls", p == "os/exec", p == "net/smtp", p == "net/rpc":
			t.Errorf("binary links %s", p)
		}
	}
}

// Anthropic analytics API (beta): flat rows, model under group, metrics under
// usage/cost. The docs' own example: "41280.000000" cents = $412.80.
func TestAnthropicAnalyticsShapes(t *testing.T) {
	u := `{"data":[{"starting_at":"2026-09-01T00:00:00Z","ending_at":"2026-09-02T00:00:00Z",
	 "group":{"model":"claude-opus-5-5","workspace_id":null},
	 "usage":{"uncached_input_tokens":1284500,"cache_creation":{"ephemeral_1h_input_tokens":5,"ephemeral_5m_input_tokens":10},
	  "cache_read_input_tokens":3200000,"output_tokens":891000,"requests":128,"total_tokens":5375515}}],
	 "data_refreshed_at":"2026-10-01T04:02:11Z","has_more":false,"next_page":null}`
	rows, f, warn, err := ParseBill([]byte(u), "t", ParseOptions{})
	if err != nil || f != FmtAnalyticsUsage || len(warn) != 0 {
		t.Fatal(err, f, warn)
	}
	r := rows[0]
	if r.Day != "2026-09-01" || r.Model != "claude-opus-5-5" || r.Input != 1284500+15+3200000 || r.Output != 891000 || r.Requests != 128 {
		t.Errorf("%+v", r)
	}
	c := `{"data":[{"starting_at":"2026-09-01T00:00:00Z","ending_at":"2026-09-02T00:00:00Z",
	 "group":{"model":"claude-opus-5-5","cost_type":"tokens","token_type":"output_tokens"},
	 "cost":{"amount":"41280.000000","currency":"USD","list_amount":"51600.000000","requests":null}},
	 {"starting_at":"2026-09-01T00:00:00Z","ending_at":"2026-10-01T00:00:00Z","group":{"model":null},
	 "cost":{"amount":"1.5","currency":"USD"}}],"has_more":false}`
	rows, f, warn, err = ParseBill([]byte(c), "t", ParseOptions{})
	if err != nil || f != FmtAnalyticsCost {
		t.Fatal(err, f)
	}
	if rows[0].Cost != 412_800_000 || rows[1].Cost != 15_000 {
		t.Errorf("costs %d %d", rows[0].Cost, rows[1].Cost)
	}
	if len(warn) != 2 || !strings.Contains(strings.Join(warn, " "), "time_bucket_width=1d") {
		t.Errorf("warnings %v", warn)
	}
}
