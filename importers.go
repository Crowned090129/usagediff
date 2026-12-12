package usagediff

import (
	"bufio"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"strconv"
	"strings"
	"time"
)

// Formats recognised for provider exports. Shapes follow the providers' API
// reference pages as read on 2026-12-09:
//   - OpenAI GET /v1/organization/usage/completions (group_by=model)
//   - OpenAI GET /v1/organization/costs (group_by=line_item; "<model>, <token kind>")
//   - Anthropic GET /v1/organizations/usage_report/messages (group_by[]=model)
//   - Anthropic GET /v1/organizations/cost_report (group_by[]=description;
//     amount is a decimal string in CENTS)
//   - Anthropic GET /v1/organizations/analytics/usage and /analytics/cost
//     (beta, read 2026-12-10): flat rows {starting_at, ending_at, group:{model..},
//     usage:{...} | cost:{amount (string, cents), currency, ...}}; use
//     time_bucket_width=1d and group_by[]=model
//   - generic CSV: day,model,input_tokens,output_tokens,requests,cost_usd
const (
	FmtOpenAIUsage    = "openai-usage"
	FmtOpenAICost     = "openai-costs"
	FmtAnthropicUsage = "anthropic-usage"
	FmtAnthropicCost  = "anthropic-cost"
	FmtAnalyticsUsage = "anthropic-analytics-usage"
	FmtAnalyticsCost  = "anthropic-analytics-cost"
	FmtCSV            = "csv"
)

// ParseOptions control normalization.
type ParseOptions struct {
	ExactModels   bool
	CustomerField string // override: field name holding the customer in logs
	FeatureField  string
}

// LoadBill reads one provider export file, auto-detecting its format.
func LoadBill(path string, po ParseOptions) (rows []BillRow, format string, warnings []string, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, "", nil, err
	}
	return ParseBill(data, path, po)
}

// ParseBill parses export bytes. JSON may be one page, an array of pages, or
// one page per line (paginated downloads concatenated).
func ParseBill(data []byte, source string, po ParseOptions) ([]BillRow, string, []string, error) {
	t := bytes.TrimSpace(data)
	if len(t) == 0 {
		return nil, "", nil, fmt.Errorf("%s: empty file", source)
	}
	if t[0] != '{' && t[0] != '[' {
		rows, err := parseBillCSV(t, source, po)
		return rows, FmtCSV, nil, err
	}
	pages, err := jsonDocs(t)
	if err != nil {
		return nil, "", nil, fmt.Errorf("%s: %w", source, err)
	}
	var rows []BillRow
	var format string
	noModel, longRows := 0, 0
	currencies := map[string]bool{}
	for _, pg := range pages {
		data, _ := pg["data"].([]any)
		if data == nil {
			if _, isBucket := pg["results"]; isBucket {
				data = []any{pg}
			} else {
				return nil, "", nil, fmt.Errorf("%s: not a recognised usage or cost export (no \"data\" array of buckets)", source)
			}
		}
		for _, bv := range data {
			b, _ := bv.(map[string]any)
			if b == nil {
				continue
			}
			day, perr := bucketDay(b)
			if perr != nil {
				return nil, "", nil, fmt.Errorf("%s: %w", source, perr)
			}
			type one struct {
				f   string
				row BillRow
				err error
			}
			var got []one
			if res, ok := b["results"].([]any); ok {
				for _, rv := range res {
					if r, _ := rv.(map[string]any); r != nil {
						f, row, err := billResult(r, day, po)
						got = append(got, one{f, row, err})
					}
				}
			} else if isMap(b["usage"]) || isMap(b["cost"]) {
				// Anthropic analytics API: one flat row per (time, group).
				if multiDay(b) {
					longRows++
				}
				f, row, err := analyticsRow(b, day, po)
				got = append(got, one{f, row, err})
			}
			for _, g := range got {
				f, row, rerr := g.f, g.row, g.err
				if rerr != nil {
					return nil, "", nil, fmt.Errorf("%s: %w", source, rerr)
				}
				if format == "" {
					format = f
				} else if format != f {
					return nil, "", nil, fmt.Errorf("%s: mixes %s and %s results; use one file per export", source, format, f)
				}
				row.Source = source
				if row.Model == "" {
					noModel++
				}
				if row.HasCost {
					currencies[row.Currency] = true
				}
				rows = append(rows, row)
			}
		}
	}
	var warn []string
	if noModel > 0 {
		hint := map[string]string{
			FmtOpenAIUsage:    "group_by=model",
			FmtOpenAICost:     "group_by=line_item",
			FmtAnthropicUsage: "group_by[]=model",
			FmtAnthropicCost:  "group_by[]=description",
			FmtAnalyticsUsage: "group_by[]=model",
			FmtAnalyticsCost:  "group_by[]=model",
		}[format]
		warn = append(warn, fmt.Sprintf("%s: %d of %d rows have no model, so they can only be compared as daily totals. Re-export with %s.", source, noModel, len(rows), hint))
	}
	if longRows > 0 {
		warn = append(warn, fmt.Sprintf("%s: %d rows cover more than one day and are counted on their first day. Re-export with time_bucket_width=1d.", source, longRows))
	}
	for c := range currencies {
		if c != "USD" {
			warn = append(warn, fmt.Sprintf("%s: currency %s; amounts are shown as-is with a $ sign.", source, c))
		}
	}
	if format == "" {
		warn = append(warn, source+": no result rows found.")
	}
	return rows, format, warn, nil
}

func billResult(r map[string]any, day string, po ParseOptions) (string, BillRow, error) {
	row := BillRow{Day: day}
	obj, _ := r["object"].(string)
	_, hasAmount := r["amount"]
	switch {
	case obj == "organization.usage.completions.result" || (obj == "" && has(r, "num_model_requests")):
		row.Provider = "openai"
		row.RawModel = str(r["model"])
		// input_tokens already includes cached and cache-write tokens.
		row.Input = num(r["input_tokens"])
		row.Output = num(r["output_tokens"])
		row.Requests = num(r["num_model_requests"])
		row.HasUsage = true
		row.Scope = firstStr(r, "project_id", "api_key_id")
		row.Model = NormalizeModel(row.RawModel, po.ExactModels)
		return FmtOpenAIUsage, row, nil

	case obj == "organization.costs.result" || (hasAmount && isMap(r["amount"])):
		row.Provider = "openai"
		amt, _ := r["amount"].(map[string]any)
		v, ok := amt["value"].(float64)
		if !ok {
			return "", row, fmt.Errorf("OpenAI cost row without numeric amount.value")
		}
		row.Cost = Micro(math.Round(v * 1e6)) // dollars
		row.HasCost = true
		row.Currency = strings.ToUpper(str(amt["currency"]))
		row.RawModel = str(r["model"])
		if row.RawModel == "" {
			if li := str(r["line_item"]); li != "" {
				if i := strings.LastIndex(li, ", "); i > 0 {
					row.RawModel = li[:i]
				} else {
					row.RawModel = li
				}
			}
		}
		row.Scope = firstStr(r, "project_id", "api_key_id")
		row.Model = NormalizeModel(row.RawModel, po.ExactModels)
		return FmtOpenAICost, row, nil

	case hasAmount:
		row.Provider = "anthropic"
		c, err := centsToMicro(str(r["amount"])) // amount is a decimal string in cents
		if err != nil {
			return "", row, err
		}
		row.Cost = c
		row.HasCost = true
		row.Currency = strings.ToUpper(str(r["currency"]))
		row.RawModel = str(r["model"])
		row.Scope = str(r["workspace_id"])
		row.Model = NormalizeModel(row.RawModel, po.ExactModels)
		return FmtAnthropicCost, row, nil

	case has(r, "uncached_input_tokens") || has(r, "cache_read_input_tokens"):
		row.Provider = "anthropic"
		row.RawModel = str(r["model"])
		in := num(r["uncached_input_tokens"]) + num(r["cache_read_input_tokens"])
		if cc, ok := r["cache_creation"].(map[string]any); ok {
			for _, v := range cc {
				in += num(v)
			}
		}
		row.Input = in
		row.Output = num(r["output_tokens"])
		row.HasUsage = true // the report has no request count
		row.Scope = firstStr(r, "workspace_id", "api_key_id")
		row.Model = NormalizeModel(row.RawModel, po.ExactModels)
		return FmtAnthropicUsage, row, nil
	}
	return "", row, fmt.Errorf("unrecognised result row (keys: %s)", keys(r))
}

func analyticsRow(b map[string]any, day string, po ParseOptions) (string, BillRow, error) {
	row := BillRow{Day: day, Provider: "anthropic"}
	g, _ := b["group"].(map[string]any)
	row.RawModel = str(g["model"])
	row.Model = NormalizeModel(row.RawModel, po.ExactModels)
	row.Scope = firstStr(g, "workspace_id", "api_key_id")
	if u, ok := b["usage"].(map[string]any); ok {
		in := num(u["uncached_input_tokens"]) + num(u["cache_read_input_tokens"])
		if cc, ok := u["cache_creation"].(map[string]any); ok {
			for _, v := range cc {
				in += num(v)
			}
		}
		row.Input, row.Output, row.Requests = in, num(u["output_tokens"]), num(u["requests"])
		row.HasUsage = true
		return FmtAnalyticsUsage, row, nil
	}
	c, _ := b["cost"].(map[string]any)
	cost, err := centsToMicro(str(c["amount"]))
	if err != nil {
		return "", row, err
	}
	row.Cost, row.HasCost, row.Currency = cost, true, strings.ToUpper(str(c["currency"]))
	return FmtAnalyticsCost, row, nil
}

func centsToMicro(s string) (Micro, error) {
	cents, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0, fmt.Errorf("Anthropic cost row with unparseable amount %q", s)
	}
	f, _ := new(big.Rat).Mul(cents, big.NewRat(10000, 1)).Float64() // 1 cent = 10,000 micro-dollars
	return Micro(math.Round(f)), nil
}

func multiDay(b map[string]any) bool {
	s, e := str(b["starting_at"]), str(b["ending_at"])
	ts, err1 := time.Parse(time.RFC3339, s)
	te, err2 := time.Parse(time.RFC3339, e)
	return err1 == nil && err2 == nil && te.Sub(ts) > 24*time.Hour
}

func bucketDay(b map[string]any) (string, error) {
	if v, ok := b["start_time"]; ok {
		f, ok := v.(float64)
		if !ok {
			return "", fmt.Errorf("bucket start_time is not a number")
		}
		return time.Unix(int64(f), 0).UTC().Format("2006-01-02"), nil
	}
	if s, ok := b["starting_at"].(string); ok {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return "", fmt.Errorf("bucket starting_at %q: %w", s, err)
		}
		return t.UTC().Format("2006-01-02"), nil
	}
	return "", fmt.Errorf("bucket without start_time or starting_at")
}

func parseBillCSV(data []byte, source string, po ParseOptions) ([]BillRow, error) {
	recs, hdr, err := readCSV(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	col := func(names ...string) int {
		for _, n := range names {
			if i, ok := hdr[n]; ok {
				return i
			}
		}
		return -1
	}
	cDay, cModel := col("day", "date"), col("model")
	cIn, cOut := col("input_tokens", "input"), col("output_tokens", "output")
	cReq, cCost := col("requests", "num_requests"), col("cost_usd", "cost")
	cProv := col("provider")
	if cDay < 0 || cModel < 0 || (cIn < 0 && cCost < 0) {
		return nil, fmt.Errorf("%s: CSV needs columns day, model and input_tokens/output_tokens and/or cost_usd", source)
	}
	var rows []BillRow
	for i, rec := range recs {
		get := func(c int) string {
			if c < 0 || c >= len(rec) {
				return ""
			}
			return strings.TrimSpace(rec[c])
		}
		day, err := toDay(get(cDay))
		if err != nil {
			return nil, fmt.Errorf("%s line %d: %w", source, i+2, err)
		}
		r := BillRow{Day: day, RawModel: get(cModel), Provider: get(cProv), Source: source}
		r.Model = NormalizeModel(r.RawModel, po.ExactModels)
		if cIn >= 0 {
			r.Input, r.Output, r.Requests = atoi(get(cIn)), atoi(get(cOut)), atoi(get(cReq))
			r.HasUsage = true
		}
		if s := get(cCost); s != "" {
			f, err := strconv.ParseFloat(strings.TrimPrefix(s, "$"), 64)
			if err != nil {
				return nil, fmt.Errorf("%s line %d: cost %q", source, i+2, s)
			}
			r.Cost, r.HasCost, r.Currency = Micro(math.Round(f*1e6)), true, "USD"
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// LoadLogs reads request logs: JSON lines (or a JSON array) of logged requests
// or raw API responses, or a CSV with a header.
func LoadLogs(path string, po ParseOptions) ([]LogRow, []string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	return ParseLogs(f, path, po)
}

// ParseLogs parses a log stream.
func ParseLogs(rd io.Reader, source string, po ParseOptions) ([]LogRow, []string, error) {
	br := bufio.NewReaderSize(rd, 1<<20)
	head, _ := br.Peek(1)
	for len(head) > 0 && (head[0] == ' ' || head[0] == '\n' || head[0] == '\r' || head[0] == '\t' || head[0] == 0xEF) {
		br.ReadByte()
		head, _ = br.Peek(1)
	}
	if len(head) == 0 {
		return nil, nil, fmt.Errorf("%s: empty file", source)
	}
	var rows []LogRow
	var warn []string
	skipped := 0
	firstErr := ""
	addObj := func(m map[string]any, line int) {
		r, err := logRow(m, po)
		if err != nil {
			skipped++
			if firstErr == "" {
				firstErr = fmt.Sprintf("line %d: %v", line, err)
			}
			return
		}
		r.Line, r.Source = line, source
		rows = append(rows, r)
	}
	switch head[0] {
	case '[':
		var arr []map[string]any
		if err := json.NewDecoder(br).Decode(&arr); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", source, err)
		}
		for i, m := range arr {
			addObj(m, i+1)
		}
	case '{':
		sc := bufio.NewScanner(br)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		line := 0
		for sc.Scan() {
			line++
			t := bytes.TrimSpace(sc.Bytes())
			if len(t) == 0 {
				continue
			}
			var m map[string]any
			d := json.NewDecoder(bytes.NewReader(t))
			d.UseNumber()
			if err := d.Decode(&m); err != nil {
				skipped++
				if firstErr == "" {
					firstErr = fmt.Sprintf("line %d: invalid JSON", line)
				}
				continue
			}
			addObj(m, line)
		}
		if err := sc.Err(); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", source, err)
		}
	default:
		data, err := io.ReadAll(br)
		if err != nil {
			return nil, nil, err
		}
		recs, hdr, err := readCSV(data)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", source, err)
		}
		names := make([]string, len(hdr))
		for k, i := range hdr {
			names[i] = k
		}
		for i, rec := range recs {
			m := map[string]any{}
			for j, v := range rec {
				if j < len(names) && v != "" {
					m[names[j]] = v
				}
			}
			addObj(m, i+2)
		}
	}
	if skipped > 0 {
		warn = append(warn, fmt.Sprintf("%s: skipped %d unusable lines (first: %s)", source, skipped, firstErr))
	}
	return rows, warn, nil
}

func logRow(m map[string]any, po ParseOptions) (LogRow, error) {
	var r LogRow
	resp, _ := m["response"].(map[string]any)
	look := func(keys ...string) any {
		for _, src := range []map[string]any{m, resp} {
			if src == nil {
				continue
			}
			for _, k := range keys {
				if v, ok := src[k]; ok && v != nil {
					return v
				}
			}
		}
		return nil
	}
	ts := look("ts", "timestamp", "time", "created_at", "created", "date", "day")
	if ts == nil {
		return r, fmt.Errorf("no timestamp (ts, timestamp, created_at, created, date)")
	}
	day, err := toDayAny(ts)
	if err != nil {
		return r, err
	}
	r.Day = day
	r.RawModel = str(look("model"))
	if r.RawModel == "" {
		return r, fmt.Errorf("no model")
	}
	r.Model = NormalizeModel(r.RawModel, po.ExactModels)
	r.RequestID = str(look("request_id", "id", "response_id"))

	u, _ := look("usage").(map[string]any)
	if u == nil {
		u = m // flat log line
	}
	var ok bool
	r.Input, r.Output, ok = tokens(u)
	if !ok {
		return r, fmt.Errorf("no token counts (usage.prompt_tokens/input_tokens or input_tokens/output_tokens)")
	}

	r.Provider = strings.ToLower(str(look("provider")))
	if r.Provider == "" {
		r.Provider = inferProvider(r.Model)
	}
	r.Customer = tag(m, po.CustomerField, "customer", "customer_id", "tenant", "tenant_id", "account_id", "org_id", "user_id", "user")
	r.Feature = tag(m, po.FeatureField, "feature", "endpoint", "route", "use_case", "workflow")
	return r, nil
}

// tokens returns total input (including cached) and output tokens from a usage
// object of any of the supported shapes.
func tokens(u map[string]any) (in, out int64, ok bool) {
	switch {
	case has(u, "prompt_tokens"): // OpenAI Chat Completions: prompt_tokens includes cached
		return num(u["prompt_tokens"]), num(u["completion_tokens"]), true
	case has(u, "input_tokens_details"): // OpenAI Responses: input_tokens includes cached
		return num(u["input_tokens"]), num(u["output_tokens"]), true
	case has(u, "cache_creation_input_tokens") || has(u, "cache_read_input_tokens"):
		// Anthropic Messages: input_tokens excludes cache reads and writes.
		return num(u["input_tokens"]) + num(u["cache_creation_input_tokens"]) + num(u["cache_read_input_tokens"]), num(u["output_tokens"]), true
	case has(u, "input_tokens") || has(u, "output_tokens"):
		return num(u["input_tokens"]), num(u["output_tokens"]), true
	}
	return 0, 0, false
}

func tag(m map[string]any, override string, keys ...string) string {
	if override != "" {
		keys = []string{override}
	}
	for _, src := range []string{"", "metadata", "tags", "labels"} {
		mm := m
		if src != "" {
			mm, _ = m[src].(map[string]any)
			if mm == nil {
				continue
			}
		}
		for _, k := range keys {
			if s := str(mm[k]); s != "" {
				return s
			}
		}
	}
	return ""
}

func inferProvider(model string) string {
	switch {
	case strings.HasPrefix(model, "claude"):
		return "anthropic"
	case strings.HasPrefix(model, "gpt"), strings.HasPrefix(model, "o1"), strings.HasPrefix(model, "o3"),
		strings.HasPrefix(model, "o4"), strings.HasPrefix(model, "chatgpt"), strings.HasPrefix(model, "text-embedding"):
		return "openai"
	}
	return ""
}

// ---- small helpers ----

func jsonDocs(t []byte) ([]map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(t))
	var out []map[string]any
	for {
		var v any
		if err := d.Decode(&v); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		switch x := v.(type) {
		case map[string]any:
			out = append(out, x)
		case []any:
			for _, e := range x {
				if m, ok := e.(map[string]any); ok {
					out = append(out, m)
				}
			}
		}
	}
	return out, nil
}

func readCSV(data []byte) ([][]string, map[string]int, error) {
	data = bytes.TrimPrefix(data, []byte("\xEF\xBB\xBF"))
	cr := csv.NewReader(bytes.NewReader(data))
	cr.FieldsPerRecord = -1
	all, err := cr.ReadAll()
	if err != nil {
		return nil, nil, err
	}
	if len(all) < 1 {
		return nil, nil, fmt.Errorf("CSV has no header")
	}
	hdr := map[string]int{}
	for i, h := range all[0] {
		hdr[strings.ToLower(strings.TrimSpace(h))] = i
	}
	return all[1:], hdr, nil
}

func toDayAny(v any) (string, error) {
	switch x := v.(type) {
	case float64:
		return unixDay(x), nil
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return "", err
		}
		return unixDay(f), nil
	case string:
		return toDay(x)
	}
	return "", fmt.Errorf("unreadable timestamp %v", v)
}

func unixDay(f float64) string {
	if f > 1e12 { // milliseconds
		f /= 1000
	}
	return time.Unix(int64(f), 0).UTC().Format("2006-01-02")
}

func toDay(s string) (string, error) {
	s = strings.TrimSpace(s)
	if f, err := strconv.ParseFloat(s, 64); err == nil && f > 1e8 {
		return unixDay(f), nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format("2006-01-02"), nil
		}
	}
	return "", fmt.Errorf("unreadable date %q", s)
}

func has(m map[string]any, k string) bool { v, ok := m[k]; return ok && v != nil }
func isMap(v any) bool                    { _, ok := v.(map[string]any); return ok }

func str(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return ""
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s := str(m[k]); s != "" {
			return s
		}
	}
	return ""
}

func num(v any) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return int64(f)
	case string:
		return atoi(x)
	}
	return 0
}

func atoi(s string) int64 {
	i, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		f, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
		return int64(f)
	}
	return i
}

func keys(m map[string]any) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	if len(ks) > 8 {
		ks = ks[:8]
	}
	return strings.Join(ks, ", ")
}
