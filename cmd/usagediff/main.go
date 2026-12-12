// Command usagediff checks an AI provider bill against your own request logs,
// entirely on your machine. It makes no network calls.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/Crowned090129/usagediff"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(s string) error { *m = append(*m, s); return nil }

const usage = `usagediff — check an AI bill against your own logs, locally.

  usagediff check -bill <export> [-bill <export> ...] -logs <file> [options]
  usagediff sample [-out dir]      write synthetic sample data to try it on

Provider exports (auto-detected):
  OpenAI   usage/completions JSON (group_by=model), costs JSON (group_by=line_item)
  Anthropic usage_report/messages JSON (group_by[]=model), cost_report JSON (group_by[]=description)
  CSV      day,model,input_tokens,output_tokens,requests,cost_usd

Logs: JSON lines (flat records or raw API responses) or CSV with a header.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "check":
		os.Exit(check(os.Args[2:]))
	case "sample":
		fs := flag.NewFlagSet("sample", flag.ExitOnError)
		out := fs.String("out", "usagediff-sample", "directory to write")
		fs.Parse(os.Args[2:])
		if _, err := usagediff.GenerateSample(*out); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		fmt.Printf("Wrote synthetic sample data to %s/. Try:\n\n  usagediff check -bill %[1]s/openai-usage.json -bill %[1]s/openai-costs.json -bill %[1]s/anthropic-usage.json -bill %[1]s/anthropic-cost.json -logs %[1]s/logs.jsonl -html report.html\n", *out)
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
}

func check(args []string) int {
	fs := flag.NewFlagSet("check", flag.ExitOnError)
	var bills, logs multi
	fs.Var(&bills, "bill", "provider usage or cost export (repeatable)")
	fs.Var(&logs, "logs", "your request logs (repeatable)")
	pricesPath := fs.String("prices", "", "optional JSON price table {\"models\":{\"<model>\":{\"input_per_mtok\":..,\"output_per_mtok\":..}}}")
	htmlOut := fs.String("html", "", "write an HTML report to this file")
	jsonOut := fs.String("json", "", "write a JSON report to this file")
	tol := fs.Float64("tolerance", 2, "percent gap per day/model treated as ok")
	minTok := fs.Int64("min-tokens", 1000, "ignore gaps smaller than this")
	exact := fs.Bool("exact-models", false, "don't strip date versions from model names")
	custField := fs.String("customer-field", "", "log field holding the customer (default: customer, customer_id, tenant, user_id, ...)")
	featField := fs.String("feature-field", "", "log field holding the feature (default: feature, endpoint, route, ...)")
	failOn := fs.Bool("fail-on-findings", false, "exit 1 when anything is found (for CI)")
	fs.Parse(args)
	if len(bills) == 0 || len(logs) == 0 {
		fmt.Fprintln(os.Stderr, "need at least one -bill and one -logs")
		return 2
	}
	po := usagediff.ParseOptions{ExactModels: *exact, CustomerField: *custField, FeatureField: *featField}

	var billRows []usagediff.BillRow
	for _, p := range bills {
		rows, f, warn, err := usagediff.LoadBill(p, po)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 2
		}
		fmt.Fprintf(os.Stderr, "read %s: %s, %d rows\n", p, f, len(rows))
		for _, w := range warn {
			fmt.Fprintln(os.Stderr, "warning:", w)
		}
		billRows = append(billRows, rows...)
	}
	var logRows []usagediff.LogRow
	for _, p := range logs {
		rows, warn, err := usagediff.LoadLogs(p, po)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 2
		}
		fmt.Fprintf(os.Stderr, "read %s: %d requests\n", p, len(rows))
		for _, w := range warn {
			fmt.Fprintln(os.Stderr, "warning:", w)
		}
		logRows = append(logRows, rows...)
	}

	opt := usagediff.Options{TolerancePct: *tol, MinTokens: *minTok}
	if *pricesPath != "" {
		b, err := os.ReadFile(*pricesPath)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return 2
		}
		var pf struct {
			Models map[string]usagediff.Price `json:"models"`
		}
		if err := json.Unmarshal(b, &pf); err != nil {
			fmt.Fprintln(os.Stderr, "error: prices file:", err)
			return 2
		}
		opt.Prices = map[string]usagediff.Price{}
		for k, v := range pf.Models {
			opt.Prices[usagediff.NormalizeModel(k, *exact)] = v
		}
	}
	fmt.Fprintln(os.Stderr)
	r := usagediff.Reconcile(billRows, logRows, opt)
	usagediff.WriteText(os.Stdout, r)

	write := func(path string, fn func(*os.File) error) bool {
		if path == "" {
			return true
		}
		f, err := os.Create(path)
		if err == nil {
			err = fn(f)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			return false
		}
		fmt.Fprintf(os.Stderr, "wrote %s\n", path)
		return true
	}
	if !write(*htmlOut, func(f *os.File) error { return usagediff.WriteHTML(f, r) }) ||
		!write(*jsonOut, func(f *os.File) error { return usagediff.WriteJSON(f, r) }) {
		return 2
	}
	if *failOn && r.Findings() > 0 {
		return 1
	}
	return 0
}
