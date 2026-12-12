# usagediff: check your AI bill against your own logs

`usagediff` compares what OpenAI or Anthropic says you used and paid with what your own application logged. It then tells you:

- **Spend missing from your logs.** This is usage the provider billed that none of your logs show. Typical causes are a worker or script that doesn't log, retries that are logged only once, a leaked or shared key, or a logging bug.
- **Duplicate log entries.** These are double-logged requests that would make your per-customer numbers wrong. They are removed before the comparison, so they can't hide a real gap.
- **Models you were billed for that your logs never mention**, and usage your logs show that the bill doesn't.
- **Spend spikes**, meaning days at 3× or more the median of the previous 7 days.
- **Cost per customer and per feature**, taken from the provider's own cost numbers. No price table is needed.

**It runs entirely on your machine.**
- It makes no network calls. A test (`TestNoNetworkInBinary`) fails if the binary ever links socket, HTTP or TLS code.
- It has no telemetry and needs no account.
- Your files are only read.

## Get it

- **In your browser, no install:** https://crowned090129.github.io/usagediff/ (click "Try with sample data" first). Your files stay in the tab.
- **Command line:** download a binary for Windows, macOS or Linux from [Releases](https://github.com/Crowned090129/usagediff/releases) (check it against `SHA256SUMS`), or with Go 1.27+:

```sh
go install github.com/Crowned090129/usagediff/cmd/usagediff@latest
```

Found a discrepancy, or a file it can't read? Please [open an issue](https://github.com/Crowned090129/usagediff/issues). Without telemetry, that's the only way I learn what breaks.

## Browser version (no install)

`go run web/build.go` builds `dist/usagediff.html`, a single 11 MB file containing the checker compiled to WebAssembly. Open it, drop your files, read the report. Its content-security policy (`connect-src 'none'`) makes the browser refuse any network request the page might make. Tested in Chromium: fetch, `sendBeacon` and WebSocket attempts were all blocked and logged as policy violations, and the only request was the page load. CSP doesn't restrict top-level navigation, so the guarantee rests on the page's own code (`web/app.js`, about 100 lines, which never navigates) plus the policy. In the browser, 300,000 log lines (38 MB) took 4.9 s. Some browsers won't open an 11 MB local file; serving the folder (`python -m http.server`) works.

## Try it in one minute (synthetic data)

```sh
go run ./cmd/usagediff sample -out sample
go run ./cmd/usagediff check -bill sample/openai-usage.json -bill sample/openai-costs.json \
  -bill sample/anthropic-usage.json -bill sample/anthropic-cost.json \
  -logs sample/logs.jsonl -html report.html
```

The sample has four planted problems:
- an unlogged background worker;
- a one-off batch job nobody logged;
- a runaway customer;
- 40 duplicated log lines.

The report should find all four. All of the sample data, including customers, traffic and prices, is invented.

## Use it on your own data

**1. Download the provider exports.** You need an admin key. These endpoints and parameters match the providers' API reference as read on 2026-12-09. Anthropic labels its two report endpoints "legacy" and points to newer `/v1/organizations/analytics/*` endpoints, which this tool doesn't read yet. Put the key in an environment variable, not on the command line.

```powershell
# OpenAI: usage by model, and costs by line item (which carries the model name)
curl.exe -s "https://api.openai.com/v1/organization/usage/completions?start_time=1761955200&bucket_width=1d&limit=31&group_by=model" -H "Authorization: Bearer $env:OPENAI_ADMIN_KEY" -o openai-usage.json
curl.exe -s "https://api.openai.com/v1/organization/costs?start_time=1761955200&limit=31&group_by=line_item" -H "Authorization: Bearer $env:OPENAI_ADMIN_KEY" -o openai-costs.json

# Anthropic: usage by model, and cost by description (which carries the model)
curl.exe -s -g "https://api.anthropic.com/v1/organizations/usage_report/messages?starting_at=2025-11-01T00:00:00Z&bucket_width=1d&limit=31&group_by[]=model" -H "x-api-key: $env:ANTHROPIC_ADMIN_KEY" -H "anthropic-version: 2023-06-01" -o anthropic-usage.json
curl.exe -s -g "https://api.anthropic.com/v1/organizations/cost_report?starting_at=2025-11-01T00:00:00Z&limit=31&group_by[]=description" -H "x-api-key: $env:ANTHROPIC_ADMIN_KEY" -H "anthropic-version: 2023-06-01" -o anthropic-cost.json
```

**Anthropic's newer analytics endpoints** (beta: `GET /v1/organizations/analytics/usage` and `/analytics/cost`) are also read. Use them with `time_bucket_width=1d&group_by[]=model`, `ending_at`, the header `anthropic-beta: analytics-usage-cost-2026-08-24`, and pass every page (`has_more`). They only cover data from 2026-01-01 on, at most 31 days per request.

Replace the start dates with your own; `start_time` is Unix seconds. If a response says `"has_more": true`, fetch the next page and pass it as another `-bill` file, or concatenate the pages into one file. Both work.

You can also give a CSV with the columns `day,model,input_tokens,output_tokens,requests,cost_usd`. That works for any provider, or for a dashboard export.

**2. Point it at your logs.** It reads JSON lines or CSV and recognises these shapes on its own:
- raw OpenAI Chat Completions responses;
- raw OpenAI Responses API responses;
- raw Anthropic Messages responses (top level or under `"response"`);
- flat records like `{"ts": ..., "request_id": ..., "model": ..., "input_tokens": ..., "output_tokens": ..., "customer": ..., "feature": ...}`.

Customer and feature tags are looked for at the top level and under `metadata`, `tags` or `labels`. Use `-customer-field` or `-feature-field` if yours have other names.

```sh
usagediff check -bill openai-usage.json -bill openai-costs.json -logs app-requests.jsonl -html report.html
```

**Options:**
- `-tolerance 2` sets the percentage gap per day and model that still counts as matching.
- `-min-tokens 1000` ignores gaps smaller than this.
- `-prices prices.json` uses list prices instead of cost exports.
- `-exact-models` keeps date versions in model names; by default `gpt-4o-2024-08-06` is matched as `gpt-4o`.
- `-json out.json` writes the full report as JSON.
- `-fail-on-findings` exits with code 1 if anything is found, for CI.

## How it decides

1. **Duplicates.** Log lines that share a request ID are counted once.
2. **Comparison window.** Only days covered by both the bill and the logs are compared, so a partial log file doesn't create fake gaps.
3. **Buckets.** Usage is grouped by UTC day and model. In each bucket, billed tokens (input including cached, plus output) are compared with logged tokens.
4. **Normalizing token counts.** OpenAI's input counts already include cached tokens. Anthropic's `input_tokens` doesn't, so cache reads and writes are added. Anthropic's cost report gives amounts in **cents** as decimal strings, while OpenAI gives **dollars** as numbers. Tests cover both, because confusing them is a silent 100× error.
5. **Cost of a gap.** This is the bucket's billed cost times the missing share of its tokens. If you pass a price table instead, the missing input and output tokens are priced at list price.
6. **Per-customer cost.** Each logged request gets a share of its bucket's billed cost, in proportion to its tokens. The unlogged part stays unattributed instead of being spread across customers.

## Limits (read before trusting a number)

- **Token-share allocation treats input and output tokens as equal in price.** Per-customer costs are therefore approximate when customers have very different input/output mixes. A price file gives exact list-price numbers, but it doesn't apply cache discounts.
- **Days are UTC.** If your logs are stamped in local time without an offset, requests near midnight land on the wrong day.
- **Only token usage is compared.** Web search, code execution, images and audio show up in cost but aren't matched against logs.
- **Request counts are compared only where the provider reports them** (OpenAI does; Anthropic's usage report doesn't).
- **Measured speed:** 1,000,000 log lines (158 MB) in 4.4 s on an AMD Ryzen 7 8700F, Windows 11. Everything is held in memory; peak memory wasn't measured.
- **Format coverage:** the formats were checked against API docs, not against real customer exports, and the tool hasn't been run on anyone's real data yet. If yours fails to parse, the error says which field it expected.

## License

MIT. See [LICENSE](LICENSE).

## Release

`go run release/build.go -version v0.1.0` writes CLI binaries for Windows, macOS (arm64 and amd64) and Linux (amd64 and arm64), plus `usagediff.html` and `SHA256SUMS`, to `dist/`. Each binary is about 4.5–4.9 MB. CI is in `.github/workflows/ci.yml` (Linux and Windows; macOS left out while the repo is private, because macOS minutes cost 10× on GitHub's free allowance).

## Develop

```sh
go test ./... -count=1
```

There are 15 tests. They cover Anthropic's new analytics format, detection of every planted problem with exact token totals, cents versus dollars, cache double-counting, every log shape, duplicates not hiding gaps, the comparison window, tolerance, model-name normalization, the HTML/JSON/text reports, and the no-network guarantee. Two deliberate bugs, a wrong cents factor and disabled de-duplication, were each caught by the tests.

The name is **usagediff** (chosen 2026-12-10; the earlier working name "aibill" was dropped because an active npm AI-spend CLI already uses it). Repository: github.com/Crowned090129/usagediff (private for now).
