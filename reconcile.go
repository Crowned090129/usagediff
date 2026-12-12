package usagediff

import (
	"math"
	"sort"
)

// Price is a per-million-token list price in USD. Cached-input discounts are
// not modelled, so price-based estimates overstate cost for cache-heavy traffic.
type Price struct {
	InputPerMTok  float64 `json:"input_per_mtok"`
	OutputPerMTok float64 `json:"output_per_mtok"`
}

func (p Price) cost(in, out int64) Micro {
	return Micro(math.Round(float64(in)*p.InputPerMTok + float64(out)*p.OutputPerMTok))
}

// Options tune what counts as a finding.
type Options struct {
	TolerancePct float64 // bucket gaps within this % of the bill are "ok" (default 2)
	MinTokens    int64   // ignore gaps smaller than this many tokens (default 1000)
	SpikeFactor  float64 // a day is a spike at this multiple of the trailing median (default 3)
	Prices       map[string]Price
}

func (o *Options) defaults() {
	if o.TolerancePct <= 0 {
		o.TolerancePct = 2
	}
	if o.MinTokens <= 0 {
		o.MinTokens = 1000
	}
	if o.SpikeFactor <= 0 {
		o.SpikeFactor = 3
	}
}

// Status of one (day, model) bucket.
const (
	StatusOK         = "ok"
	StatusUnlogged   = "unlogged"    // provider reports more than your logs
	StatusOverlogged = "over-logged" // your logs report more than the provider
	StatusBillOnly   = "bill-only"   // provider billed a model your logs never mention
	StatusLogOnly    = "log-only"    // your logs mention usage the provider does not report
	StatusCostOnly   = "cost-only"   // the provider export has cost but no token usage
)

// Bucket is the comparison for one (day, model).
type Bucket struct {
	Key
	BillIn, BillOut, BillReq int64
	LogIn, LogOut, LogReq    int64
	BillCost                 Micro
	HasBillCost              bool
	GapTokens                int64   // bill minus logs
	GapPct                   float64 // of the bill's tokens
	GapCost                  Micro   // estimated cost of the gap (positive gaps only)
	Status                   string
}

// Duplicate is a request ID that appears more than once in the logs.
type Duplicate struct {
	RequestID string
	Count     int
	Lines     []int
	Source    string
}

// Spike is a day whose spend (or tokens, without cost data) jumped.
type Spike struct {
	Day    string
	Value  float64
	Median float64
	Unit   string
}

// Alloc is cost attributed to a customer or feature.
type Alloc struct {
	Name     string
	Requests int64
	Tokens   int64
	Cost     Micro
	Share    float64 // of attributed cost
}

// Report is the full result of a reconciliation.
type Report struct {
	FirstDay, LastDay string // comparison window (overlap of bill and logs)
	BillRows, LogRows int
	OutsideWindow     int // bill rows outside the window, not compared

	BillTokens, LogTokens     int64
	BillRequests, LogRequests int64
	BillCost                  Micro
	HasCost                   bool
	LoggedCost                Micro // cost attributed to logged requests
	UntrackedCost             Micro // estimated cost of usage missing from logs
	UntrackedTokens           int64

	CostMethod  string
	SpikeFactor float64
	Buckets     []Bucket
	Duplicates  []Duplicate
	DupTokens   int64
	Spikes      []Spike
	Customers   []Alloc
	Features    []Alloc
	NoCustomer  int64 // logged requests without a customer tag
	Notes       []string
}

// Findings counts the buckets that are not ok.
func (r *Report) Findings() int {
	n := len(r.Duplicates) + len(r.Spikes)
	for _, b := range r.Buckets {
		if b.Status != StatusOK && b.Status != StatusCostOnly {
			n++
		}
	}
	return n
}

// Reconcile compares provider exports with request logs.
func Reconcile(bills []BillRow, logs []LogRow, opt Options) *Report {
	opt.defaults()
	r := &Report{BillRows: len(bills), LogRows: len(logs), SpikeFactor: opt.SpikeFactor}

	// 1. Drop duplicate request IDs before aggregating, so double-logging can't
	// hide a real gap. Report them.
	seen := map[string]bool{}
	var uniq []LogRow
	for _, l := range logs {
		k := l.Provider + "\x00" + l.RequestID
		if l.RequestID != "" && seen[k] {
			continue
		}
		seen[k] = true
		uniq = append(uniq, l)
	}
	if len(uniq) != len(logs) {
		first := map[string]LogRow{}
		idx := map[string]int{}
		for _, l := range logs {
			if l.RequestID == "" {
				continue
			}
			k := l.Provider + "\x00" + l.RequestID
			f, ok := first[k]
			if !ok {
				first[k] = l
				continue
			}
			i, ok := idx[k]
			if !ok {
				r.Duplicates = append(r.Duplicates, Duplicate{RequestID: l.RequestID, Count: 1, Lines: []int{f.Line}, Source: f.Source})
				i = len(r.Duplicates) - 1
				idx[k] = i
			}
			r.Duplicates[i].Count++
			r.Duplicates[i].Lines = append(r.Duplicates[i].Lines, l.Line)
			r.DupTokens += l.Input + l.Output
		}
	}
	logs = uniq

	// 2. Comparison window = overlap of the day ranges covered by each side.
	bMin, bMax := dayRange(len(bills), func(i int) string { return bills[i].Day })
	lMin, lMax := dayRange(len(logs), func(i int) string { return logs[i].Day })
	if bMin == "" || lMin == "" {
		r.Notes = append(r.Notes, "Nothing to compare: one side has no rows.")
		return r
	}
	r.FirstDay, r.LastDay = maxS(bMin, lMin), minS(bMax, lMax)
	if r.FirstDay > r.LastDay {
		r.Notes = append(r.Notes, "The bill ("+bMin+".."+bMax+") and the logs ("+lMin+".."+lMax+") cover different days; nothing overlaps.")
		return r
	}
	in := func(d string) bool { return d >= r.FirstDay && d <= r.LastDay }
	if bMin < r.FirstDay || bMax > r.LastDay || lMin < r.FirstDay || lMax > r.LastDay {
		r.Notes = append(r.Notes, "Only days covered by both the bill and the logs ("+r.FirstDay+" to "+r.LastDay+") are compared.")
	}

	// 3. Aggregate.
	bk := map[Key]*Bucket{}
	get := func(k Key) *Bucket {
		b := bk[k]
		if b == nil {
			b = &Bucket{Key: k}
			bk[k] = b
		}
		return b
	}
	usageModels := map[Key]bool{}
	dayCost := map[string]Micro{}
	dayTok := map[string]float64{}
	for _, b := range bills {
		if !in(b.Day) {
			r.OutsideWindow++
			continue
		}
		k := Key{b.Day, b.Model}
		if b.HasUsage {
			x := get(k)
			x.BillIn += b.Input
			x.BillOut += b.Output
			x.BillReq += b.Requests
			usageModels[k] = true
			r.BillTokens += b.Input + b.Output
			r.BillRequests += b.Requests
			dayTok[b.Day] += float64(b.Input + b.Output)
		}
		if b.HasCost {
			r.HasCost = true
			r.BillCost += b.Cost
			dayCost[b.Day] += b.Cost
			if b.Model != "" {
				x := get(k)
				x.BillCost += b.Cost
				x.HasBillCost = true
			}
		}
	}
	for _, l := range logs {
		if !in(l.Day) {
			continue
		}
		x := get(Key{l.Day, l.Model})
		x.LogIn += l.Input
		x.LogOut += l.Output
		x.LogReq++
		r.LogTokens += l.Input + l.Output
		r.LogRequests++
	}

	// 4. Classify buckets and price the gaps.
	switch {
	case len(opt.Prices) > 0:
		r.CostMethod = "list prices from your prices file (input/output per million tokens; cache discounts not applied)"
	case r.HasCost:
		r.CostMethod = "provider-reported cost per day and model, split by each request's share of that bucket's tokens"
	default:
		r.CostMethod = "none: no cost export and no prices file, so results are in tokens only"
	}
	tol := opt.TolerancePct / 100
	for k, b := range bk {
		bt, lt := b.BillIn+b.BillOut, b.LogIn+b.LogOut
		b.GapTokens = bt - lt
		if bt > 0 {
			b.GapPct = float64(b.GapTokens) / float64(bt) * 100
		}
		hasUsage := usageModels[k]
		switch {
		case !hasUsage && lt == 0 && b.HasBillCost:
			b.Status = StatusCostOnly
		case !hasUsage && lt > 0 && !b.HasBillCost:
			b.Status = StatusLogOnly
		case !hasUsage && lt > 0 && b.HasBillCost:
			b.Status = StatusCostOnly // cost-only export: cannot compare tokens
		case lt == 0 && bt > 0:
			b.Status = StatusBillOnly
		case b.GapTokens >= opt.MinTokens && float64(b.GapTokens) > tol*float64(bt):
			b.Status = StatusUnlogged
		case -b.GapTokens >= opt.MinTokens && float64(-b.GapTokens) > tol*float64(bt):
			b.Status = StatusOverlogged
		default:
			b.Status = StatusOK
		}
		if b.Status == StatusUnlogged || b.Status == StatusBillOnly {
			b.GapCost = gapCost(b, opt.Prices)
			r.UntrackedCost += b.GapCost
			r.UntrackedTokens += b.GapTokens
		}
		r.Buckets = append(r.Buckets, *b)
	}
	sort.Slice(r.Buckets, func(i, j int) bool {
		a, c := r.Buckets[i], r.Buckets[j]
		if a.Day != c.Day {
			return a.Day < c.Day
		}
		return a.Model < c.Model
	})

	// 5. Attribute cost to customers and features.
	cust, feat := map[string]*Alloc{}, map[string]*Alloc{}
	for _, l := range logs {
		if !in(l.Day) {
			continue
		}
		c := rowCost(l, bk[Key{l.Day, l.Model}], opt.Prices)
		r.LoggedCost += c
		if l.Customer == "" {
			r.NoCustomer++
		}
		add(cust, orNone(l.Customer), l, c)
		add(feat, orNone(l.Feature), l, c)
	}
	r.Customers = sorted(cust, r.LoggedCost)
	r.Features = sorted(feat, r.LoggedCost)

	// 6. Spikes on daily spend (or tokens when there is no cost).
	if len(dayCost) > 0 {
		r.Spikes = spikes(dayCost2f(dayCost), opt.SpikeFactor, "USD")
	} else {
		r.Spikes = spikes(dayTok, opt.SpikeFactor, "tokens")
	}

	if r.BillTokens == 0 && r.HasCost {
		r.Notes = append(r.Notes, "The bill has cost but no token usage; add the usage export to compare tokens.")
	}
	return r
}

func gapCost(b *Bucket, prices map[string]Price) Micro {
	if p, ok := prices[b.Model]; ok {
		gi, go_ := b.BillIn-b.LogIn, b.BillOut-b.LogOut
		if gi < 0 {
			gi = 0
		}
		if go_ < 0 {
			go_ = 0
		}
		return p.cost(gi, go_)
	}
	bt := b.BillIn + b.BillOut
	if b.HasBillCost && bt > 0 {
		return Micro(math.Round(float64(b.BillCost) * float64(b.GapTokens) / float64(bt)))
	}
	return 0
}

func rowCost(l LogRow, b *Bucket, prices map[string]Price) Micro {
	if p, ok := prices[l.Model]; ok {
		return p.cost(l.Input, l.Output)
	}
	if b == nil || !b.HasBillCost {
		return 0
	}
	// Denominator is the larger of billed and logged tokens, so usage missing
	// from the logs stays unattributed instead of being spread over customers.
	den := b.BillIn + b.BillOut
	if lt := b.LogIn + b.LogOut; lt > den {
		den = lt
	}
	if den == 0 {
		return 0
	}
	return Micro(math.Round(float64(b.BillCost) * float64(l.Input+l.Output) / float64(den)))
}

func add(m map[string]*Alloc, name string, l LogRow, c Micro) {
	a := m[name]
	if a == nil {
		a = &Alloc{Name: name}
		m[name] = a
	}
	a.Requests++
	a.Tokens += l.Input + l.Output
	a.Cost += c
}

func sorted(m map[string]*Alloc, total Micro) []Alloc {
	out := make([]Alloc, 0, len(m))
	for _, a := range m {
		if total > 0 {
			a.Share = float64(a.Cost) / float64(total) * 100
		}
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cost != out[j].Cost {
			return out[i].Cost > out[j].Cost
		}
		if out[i].Tokens != out[j].Tokens {
			return out[i].Tokens > out[j].Tokens
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func spikes(byDay map[string]float64, factor float64, unit string) []Spike {
	days := make([]string, 0, len(byDay))
	for d := range byDay {
		days = append(days, d)
	}
	sort.Strings(days)
	var out []Spike
	for i, d := range days {
		lo := i - 7
		if lo < 0 {
			lo = 0
		}
		prev := make([]float64, 0, 7)
		for _, p := range days[lo:i] {
			prev = append(prev, byDay[p])
		}
		if len(prev) < 3 {
			continue
		}
		med := median(prev)
		if med > 0 && byDay[d] >= factor*med {
			out = append(out, Spike{Day: d, Value: byDay[d], Median: med, Unit: unit})
		}
	}
	return out
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

func dayCost2f(m map[string]Micro) map[string]float64 {
	out := make(map[string]float64, len(m))
	for k, v := range m {
		out[k] = v.Usd()
	}
	return out
}

func dayRange(n int, day func(int) string) (lo, hi string) {
	for i := 0; i < n; i++ {
		d := day(i)
		if d == "" {
			continue
		}
		if lo == "" || d < lo {
			lo = d
		}
		if d > hi {
			hi = d
		}
	}
	return
}

func orNone(s string) string {
	if s == "" {
		return "(untagged)"
	}
	return s
}

func maxS(a, b string) string {
	if a > b {
		return a
	}
	return b
}

func minS(a, b string) string {
	if a < b {
		return a
	}
	return b
}
