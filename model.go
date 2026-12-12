// Package usagediff reconciles an AI provider's usage and cost exports against the
// caller's own request logs. Everything runs locally; the package makes no
// network calls.
package usagediff

import (
	"regexp"
	"strings"
)

// Micro is an amount in millionths of a currency unit (USD unless stated).
type Micro int64

// Usd formats a Micro amount as dollars.
func (m Micro) Usd() float64 { return float64(m) / 1e6 }

// BillRow is one provider-reported aggregate: what the provider says was used
// (tokens, requests) and/or charged (cost) for a model on a UTC day.
type BillRow struct {
	Day      string // YYYY-MM-DD, UTC
	Provider string
	Model    string // normalized
	RawModel string
	Input    int64 // all input tokens, cached and uncached
	Output   int64
	Requests int64
	HasUsage bool  // tokens/requests are populated
	Cost     Micro // provider-reported charge
	HasCost  bool
	Currency string
	Scope    string // project / workspace / api key, when the export has it
	Source   string // file it came from
}

// LogRow is one request from the caller's own logs.
type LogRow struct {
	Day       string
	Provider  string
	Model     string
	RawModel  string
	RequestID string
	Input     int64
	Output    int64
	Customer  string
	Feature   string
	Line      int
	Source    string
}

// Key identifies a reconciliation bucket.
type Key struct{ Day, Model string }

var dateSuffix = regexp.MustCompile(`-(\d{4}-\d{2}-\d{2}|\d{8})$`)

// NormalizeModel lowercases and trims a model name and, unless exact is set,
// strips a trailing date version (gpt-4o-2024-08-06 -> gpt-4o,
// claude-sonnet-4-20250514 -> claude-sonnet-4) so request-side aliases match
// bill-side versioned names.
func NormalizeModel(m string, exact bool) string {
	m = strings.ToLower(strings.TrimSpace(m))
	if !exact {
		m = dateSuffix.ReplaceAllString(m, "")
	}
	return m
}
