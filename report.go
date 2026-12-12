package usagediff

import (
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"strings"
)

func usd(m Micro) string {
	v := m.Usd()
	if v < 0 {
		return "-" + usd(-m)
	}
	if v >= 100 {
		return fmt.Sprintf("$%s", commas(int64(v+0.5)))
	}
	return fmt.Sprintf("$%.2f", v)
}

func commas(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

func pct(a, b int64) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b) * 100
}

// WriteText writes a plain-text report.
func WriteText(w io.Writer, r *Report) {
	p := func(f string, a ...any) { fmt.Fprintf(w, f, a...) }
	p("AI bill check  %s to %s\n", r.FirstDay, r.LastDay)
	p("%s\n\n", strings.Repeat("=", 44))
	if r.FirstDay == "" || r.FirstDay > r.LastDay {
		for _, n := range r.Notes {
			p("%s\n", n)
		}
		return
	}

	p("Provider reports  %s tokens", commas(r.BillTokens))
	if r.HasCost {
		p(", %s billed", usd(r.BillCost))
	}
	p("\nYour logs show    %s tokens in %s requests (after removing duplicates)\n", commas(r.LogTokens), commas(r.LogRequests))
	if r.BillTokens > 0 {
		p("Logged share      %.1f%% of billed tokens\n", pct(r.LogTokens, r.BillTokens))
	}
	p("\n")
	if r.UntrackedTokens > 0 {
		p("MISSING FROM YOUR LOGS  %s tokens", commas(r.UntrackedTokens))
		if r.UntrackedCost > 0 {
			p(" ~ %s", usd(r.UntrackedCost))
		}
		p("\n  Usage the provider counted that your logs don't. Common causes: a service or\n  script that doesn't log, retries logged once, a leaked or shared key, a\n  logging bug. See the buckets below.\n\n")
	} else {
		p("No usage missing from your logs beyond tolerance.\n\n")
	}

	var bad []Bucket
	for _, b := range r.Buckets {
		if b.Status != StatusOK && b.Status != StatusCostOnly {
			bad = append(bad, b)
		}
	}
	if len(bad) > 0 {
		p("Mismatched day/model buckets (%d of %d)\n", len(bad), len(r.Buckets))
		p("  %-10s  %-26s  %-12s  %14s  %14s  %8s  %10s\n", "day", "model", "status", "billed tok", "logged tok", "gap", "gap cost")
		for i, b := range bad {
			if i == 25 {
				p("  ... %d more (use -json or -html for all)\n", len(bad)-25)
				break
			}
			gc := ""
			if b.GapCost > 0 {
				gc = usd(b.GapCost)
			}
			p("  %-10s  %-26s  %-12s  %14s  %14s  %7.1f%%  %10s\n", b.Day, trunc(b.Model, 26), b.Status,
				commas(b.BillIn+b.BillOut), commas(b.LogIn+b.LogOut), b.GapPct, gc)
		}
		p("\n")
	}

	if len(r.Duplicates) > 0 {
		p("Duplicate request IDs in your logs: %d IDs, %s extra tokens (removed before comparing)\n", len(r.Duplicates), commas(r.DupTokens))
		for i, d := range r.Duplicates {
			if i == 10 {
				p("  ... %d more\n", len(r.Duplicates)-10)
				break
			}
			p("  %s  x%d  lines %v\n", d.RequestID, d.Count, d.Lines)
		}
		p("\n")
	}

	if len(r.Spikes) > 0 {
		p("Spend spikes (day >= %gx the median of the prior 7 days)\n", r.SpikeFactor)
		for _, s := range r.Spikes {
			p("  %s  %s vs median %s\n", s.Day, fmtVal(s.Value, s.Unit), fmtVal(s.Median, s.Unit))
		}
		p("\n")
	}

	allocs := func(title string, a []Alloc) {
		p("%s\n", title)
		p("  %-28s  %10s  %14s  %10s  %6s\n", "", "requests", "tokens", "cost", "share")
		for i, x := range a {
			if i == 15 {
				p("  ... %d more\n", len(a)-15)
				break
			}
			p("  %-28s  %10s  %14s  %10s  %5.1f%%\n", trunc(x.Name, 28), commas(x.Requests), commas(x.Tokens), usd(x.Cost), x.Share)
		}
		p("\n")
	}
	if len(r.Customers) > 0 {
		allocs("Cost by customer", r.Customers)
	}
	if len(r.Features) > 1 || (len(r.Features) == 1 && r.Features[0].Name != "(untagged)") {
		allocs("Cost by feature", r.Features)
	}
	if r.NoCustomer > 0 {
		p("%s logged requests (%.0f%%) have no customer tag.\n\n", commas(r.NoCustomer), pct(r.NoCustomer, r.LogRequests))
	}
	p("Cost method: %s.\n", r.CostMethod)
	if r.OutsideWindow > 0 {
		p("%d bill rows fall outside the compared days and were skipped.\n", r.OutsideWindow)
	}
	for _, n := range r.Notes {
		p("%s\n", n)
	}
	p("Nothing left this machine.\n")
}

func fmtVal(v float64, unit string) string {
	if unit == "USD" {
		return fmt.Sprintf("$%.2f", v)
	}
	return commas(int64(v)) + " tokens"
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "~"
}

// WriteJSON writes the report as JSON.
func WriteJSON(w io.Writer, r *Report) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(r)
}

// WriteHTML writes a self-contained HTML report (no external assets, no scripts).
func WriteHTML(w io.Writer, r *Report) error {
	return htmlTpl.Execute(w, r)
}

var htmlTpl = template.Must(template.New("r").Funcs(template.FuncMap{
	"usd":    usd,
	"commas": commas,
	"pct":    pct,
	"add":    func(a, b int64) int64 { return a + b },
	"bad":    func(s string) bool { return s != StatusOK && s != StatusCostOnly },
	"f1":     func(f float64) string { return fmt.Sprintf("%.1f", f) },
	"val":    fmtVal,
}).Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>AI bill check {{.FirstDay}} to {{.LastDay}}</title>
<style>
:root{--fg:#1a1a1a;--mut:#666;--line:#e3e3e3;--bad:#b42318;--warn:#b54708;--ok:#067647;--bg:#fff}
@media (prefers-color-scheme:dark){:root{--fg:#ececec;--mut:#9a9a9a;--line:#333;--bad:#f97066;--warn:#fdb022;--ok:#47cd89;--bg:#141414}}
body{font:15px/1.5 system-ui,sans-serif;color:var(--fg);background:var(--bg);max-width:1000px;margin:2rem auto;padding:0 1rem}
h1{font-size:1.4rem;margin:0 0 .2rem}h2{font-size:1.05rem;margin:2rem 0 .5rem}
.mut{color:var(--mut)}.tiles{display:grid;grid-template-columns:repeat(auto-fit,minmax(200px,1fr));gap:.8rem;margin:1.2rem 0}
.tile{border:1px solid var(--line);border-radius:8px;padding:.8rem}.tile b{display:block;font-size:1.4rem;font-variant-numeric:tabular-nums}
.bad{color:var(--bad)}.warn{color:var(--warn)}.ok{color:var(--ok)}
table{border-collapse:collapse;width:100%;font-variant-numeric:tabular-nums}th,td{padding:.35rem .5rem;border-bottom:1px solid var(--line);text-align:right}
th:first-child,td:first-child,th:nth-child(2),td:nth-child(2){text-align:left}th{font-weight:600;color:var(--mut)}
</style></head><body>
<h1>AI bill check</h1>
<div class="mut">{{.FirstDay}} to {{.LastDay}} · generated locally, nothing was uploaded</div>
{{if and .FirstDay (le .FirstDay .LastDay)}}
<div class="tiles">
<div class="tile">Provider reports<b>{{commas .BillTokens}}</b>tokens{{if .HasCost}} · {{usd .BillCost}}{{end}}</div>
<div class="tile">Your logs show<b>{{commas .LogTokens}}</b>tokens · {{f1 (pct .LogTokens .BillTokens)}}% of billed</div>
<div class="tile">Missing from your logs<b class="{{if gt .UntrackedTokens 0}}bad{{else}}ok{{end}}">{{if gt .UntrackedCost 0}}{{usd .UntrackedCost}}{{else}}{{commas .UntrackedTokens}}{{end}}</b>{{if gt .UntrackedCost 0}}{{commas .UntrackedTokens}} tokens{{else}}tokens{{end}}</div>
<div class="tile">Duplicate log entries<b class="{{if .Duplicates}}warn{{else}}ok{{end}}">{{len .Duplicates}}</b>{{commas .DupTokens}} extra tokens</div>
</div>
<h2>Day / model buckets</h2>
<table><tr><th>Day</th><th>Model</th><th>Status</th><th>Billed tokens</th><th>Logged tokens</th><th>Gap</th><th>Gap cost</th></tr>
{{range .Buckets}}<tr><td>{{.Day}}</td><td>{{.Model}}</td><td class="{{if bad .Status}}bad{{else}}ok{{end}}">{{.Status}}</td><td>{{commas (add .BillIn .BillOut)}}</td><td>{{commas (add .LogIn .LogOut)}}</td><td>{{f1 .GapPct}}%</td><td>{{if gt .GapCost 0}}{{usd .GapCost}}{{end}}</td></tr>
{{end}}</table>
{{if .Spikes}}<h2>Spend spikes</h2><table><tr><th>Day</th><th></th><th>Value</th><th>Prior 7-day median</th></tr>
{{range .Spikes}}<tr><td>{{.Day}}</td><td></td><td class="warn">{{val .Value .Unit}}</td><td>{{val .Median .Unit}}</td></tr>{{end}}</table>{{end}}
{{if .Duplicates}}<h2>Duplicate request IDs</h2><table><tr><th>Request ID</th><th>Source</th><th>Count</th><th>Lines</th></tr>
{{range .Duplicates}}<tr><td>{{.RequestID}}</td><td>{{.Source}}</td><td>{{.Count}}</td><td>{{.Lines}}</td></tr>{{end}}</table>{{end}}
<h2>Cost by customer</h2><table><tr><th>Customer</th><th></th><th>Requests</th><th>Tokens</th><th>Cost</th><th>Share</th></tr>
{{range .Customers}}<tr><td>{{.Name}}</td><td></td><td>{{commas .Requests}}</td><td>{{commas .Tokens}}</td><td>{{usd .Cost}}</td><td>{{f1 .Share}}%</td></tr>{{end}}</table>
<h2>Cost by feature</h2><table><tr><th>Feature</th><th></th><th>Requests</th><th>Tokens</th><th>Cost</th><th>Share</th></tr>
{{range .Features}}<tr><td>{{.Name}}</td><td></td><td>{{commas .Requests}}</td><td>{{commas .Tokens}}</td><td>{{usd .Cost}}</td><td>{{f1 .Share}}%</td></tr>{{end}}</table>
{{end}}
<p class="mut">Cost method: {{.CostMethod}}.{{range .Notes}} {{.}}{{end}}</p>
</body></html>
`))
