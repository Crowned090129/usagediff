//go:build js && wasm

// Command usagediff-wasm exposes the checker to a web page. Files are handed in
// as strings by the page; nothing is fetched or sent.
package main

import (
	"bytes"
	"fmt"
	"strings"
	"syscall/js"

	"github.com/Crowned090129/usagediff"
)

func main() {
	js.Global().Set("usagediffCheck", js.FuncOf(check))
	js.Global().Set("usagediffSample", js.FuncOf(sample))
	js.Global().Set("usagediffReady", true)
	select {}
}

// check(files, opts): files is an array of {name, text, role: "bill"|"logs"};
// opts is {tolerance, exactModels}. Returns {text, html, json, log, error}.
func check(_ js.Value, args []js.Value) (ret any) {
	defer func() {
		if r := recover(); r != nil {
			ret = map[string]any{"error": fmt.Sprint("internal error: ", r)}
		}
	}()
	if len(args) < 1 {
		return map[string]any{"error": "no files"}
	}
	files := args[0]
	po := usagediff.ParseOptions{}
	opt := usagediff.Options{}
	if len(args) > 1 && args[1].Type() == js.TypeObject {
		if v := args[1].Get("tolerance"); v.Type() == js.TypeNumber {
			opt.TolerancePct = v.Float()
		}
		if v := args[1].Get("exactModels"); v.Type() == js.TypeBoolean {
			po.ExactModels = v.Bool()
		}
	}
	var log []string
	var bills []usagediff.BillRow
	var logs []usagediff.LogRow
	for i := 0; i < files.Length(); i++ {
		f := files.Index(i)
		name, text, role := f.Get("name").String(), f.Get("text").String(), f.Get("role").String()
		if role == "bill" {
			rows, format, warn, err := usagediff.ParseBill([]byte(text), name, po)
			if err != nil {
				return map[string]any{"error": err.Error(), "log": strings.Join(log, "\n")}
			}
			log = append(log, fmt.Sprintf("%s: %s, %d rows", name, format, len(rows)))
			log = append(log, prefix(warn)...)
			bills = append(bills, rows...)
		} else {
			rows, warn, err := usagediff.ParseLogs(strings.NewReader(text), name, po)
			if err != nil {
				return map[string]any{"error": err.Error(), "log": strings.Join(log, "\n")}
			}
			log = append(log, fmt.Sprintf("%s: %d requests", name, len(rows)))
			log = append(log, prefix(warn)...)
			logs = append(logs, rows...)
		}
	}
	if len(bills) == 0 || len(logs) == 0 {
		return map[string]any{"error": "Add at least one provider export and one log file.", "log": strings.Join(log, "\n")}
	}
	r := usagediff.Reconcile(bills, logs, opt)
	var t, h, j bytes.Buffer
	usagediff.WriteText(&t, r)
	if err := usagediff.WriteHTML(&h, r); err != nil {
		return map[string]any{"error": err.Error()}
	}
	if err := usagediff.WriteJSON(&j, r); err != nil {
		return map[string]any{"error": err.Error()}
	}
	return map[string]any{"text": t.String(), "html": h.String(), "json": j.String(), "log": strings.Join(log, "\n")}
}

func prefix(w []string) []string {
	out := make([]string, len(w))
	for i, s := range w {
		out[i] = "warning: " + s
	}
	return out
}

// sample() returns the synthetic sample as an array of {name, text, role}.
func sample(_ js.Value, _ []js.Value) any {
	files, _ := usagediff.SampleFiles()
	var out []any
	for _, n := range []string{"openai-usage.json", "openai-costs.json", "anthropic-usage.json", "anthropic-cost.json", "logs.jsonl"} {
		role := "bill"
		if n == "logs.jsonl" {
			role = "logs"
		}
		out = append(out, map[string]any{"name": n, "text": string(files[n]), "role": role})
	}
	return out
}
