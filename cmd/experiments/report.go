package main

import (
	"fmt"
	"strings"
)

func pct(part, whole int) string {
	if whole == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(part)/float64(whole))
}

func summary(r Results) string {
	var b strings.Builder
	for _, row := range r.Outage {
		fmt.Fprintf(&b, "outage   %-40s %s ok  mean %.0f ms  %d sent to the dead provider\n",
			row.Strategy, pct(row.Succeeded, row.Requests), row.MeanMS, row.SentToDeadProvider)
	}
	for _, row := range r.Noisy {
		fmt.Fprintf(&b, "noisy    batch limit: %-27s app %s ok  provider throttled %d\n",
			row.Limit, pct(row.AppSucceeded, row.AppRequests), row.ProviderThrottled)
	}
	for _, row := range r.Budget {
		fmt.Fprintf(&b, "budget   %-40s admitted %d  spent $%.2f of $%.2f\n", row.Mode, row.Admitted, row.SpentUSD, row.CapUSD)
	}
	for _, row := range r.Cache {
		fmt.Fprintf(&b, "cache    %-40s %d provider calls for %d requests  spent $%.2f\n",
			row.Config, row.ProviderCalls, row.Requests, row.SpentUSD)
	}
	for _, row := range r.Cancel {
		fmt.Fprintf(&b, "hang-up  %-40s %d tokens generated for %d read  billed $%.2f\n",
			row.Config, row.TokensGenerated, row.TokensRead, row.BilledUSD)
	}
	o := r.Overhead
	fmt.Fprintf(&b, "overhead p50 %.2f ms direct, %.2f ms through the gateway (+%.2f ms)\n", o.DirectP50MS, o.GatewayP50MS, o.AddedP50MS)
	return b.String()
}

// verify lists every conclusion in the README that these results do not support.
func verify(r Results) []string {
	var out []string
	bad := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }

	direct, failover, breaker := r.Outage[0], r.Outage[1], r.Outage[2]
	if direct.Succeeded == direct.Requests {
		bad("outage: the single-provider caller lost nothing, so the outage did not happen")
	}
	for _, row := range []OutageRow{failover, breaker} {
		if row.Succeeded != row.Requests {
			bad("outage: %s lost %d requests", row.Strategy, row.Requests-row.Succeeded)
		}
	}
	if breaker.SentToDeadProvider*3 > failover.SentToDeadProvider {
		bad("outage: the breaker sent %d requests to the dead provider against %d without it",
			breaker.SentToDeadProvider, failover.SentToDeadProvider)
	}
	if breaker.MeanMS >= failover.MeanMS {
		bad("outage: the breaker did not lower mean latency (%.0f ms against %.0f ms)", breaker.MeanMS, failover.MeanMS)
	}

	none, byRequests, byTokens := r.Noisy[0], r.Noisy[1], r.Noisy[2]
	if none.AppSucceeded == none.AppRequests || byRequests.AppSucceeded == byRequests.AppRequests {
		bad("noisy neighbour: the app was unaffected without a token limit")
	}
	if byTokens.AppSucceeded != byTokens.AppRequests || byTokens.ProviderThrottled != 0 {
		bad("noisy neighbour: with a token limit the app lost %d requests and the provider throttled %d",
			byTokens.AppRequests-byTokens.AppSucceeded, byTokens.ProviderThrottled)
	}

	naive, reserved := r.Budget[0], r.Budget[1]
	if naive.OverUSD <= 0 {
		bad("budget: check-then-spend did not overshoot")
	}
	if reserved.SpentUSD > reserved.CapUSD || reserved.Admitted == 0 {
		bad("budget: reservation spent $%.4f against a $%.2f cap", reserved.SpentUSD, reserved.CapUSD)
	}

	plain, cached, coalesced := r.Cache[0], r.Cache[1], r.Cache[2]
	if plain.ProviderCalls != int64(plain.Requests) {
		bad("cache: with no cache every request should reach the provider")
	}
	if coalesced.ProviderCalls != 60 {
		bad("cache: coalescing made %d provider calls for 60 distinct questions", coalesced.ProviderCalls)
	}
	if cached.ProviderCalls <= coalesced.ProviderCalls*2 {
		bad("cache: a cache without coalescing absorbed the burst (%d calls)", cached.ProviderCalls)
	}

	kept, cancelled := r.Cancel[0], r.Cancel[1]
	if cancelled.TokensGenerated*2 > kept.TokensGenerated {
		bad("hang-up: cancelling saved too little (%d tokens against %d)", cancelled.TokensGenerated, kept.TokensGenerated)
	}
	if r.Overhead.AddedP50MS > 5 {
		bad("overhead: the gateway adds %.2f ms at the median", r.Overhead.AddedP50MS)
	}
	return out
}

func markdown(r Results, chart string) string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }

	w("# Results\n")
	w("Produced by `go run ./cmd/experiments`. Each experiment runs the real gateway over real HTTP against")
	w("the mock provider, with one protection switched off and then on. Timing-dependent numbers move a")
	w("little between runs; `-check` fails the build if a conclusion stops holding.\n")
	if chart != "" {
		w("![What each protection is worth](%s)\n", chart)
	}

	w("## 1. A provider outage\n")
	w("900 requests from 30 concurrent callers. The primary provider accepts connections and stops answering")
	w("for the middle third of the run. Provider timeout 250 ms; the breaker opens after 5 failures and")
	w("probes again every 500 ms.\n")
	w("| Strategy | Succeeded | Mean latency | p50 | p99 | Requests sent to the dead provider |")
	w("|---|---|---|---|---|---|")
	for _, row := range r.Outage {
		w("| %s | %d/%d (%s) | %.0f ms | %.0f ms | %.0f ms | %d |", row.Strategy, row.Succeeded, row.Requests,
			pct(row.Succeeded, row.Requests), row.MeanMS, row.P50MS, row.P99MS, row.SentToDeadProvider)
	}

	w("\n## 2. A noisy neighbour\n")
	w("An interactive app sends 40 small requests a second for 3 seconds. A batch job on another team sends")
	w("prompts of about 2,000 tokens as fast as it is allowed to. They share a provider that serves 40,000")
	w("tokens a second in total. Only the batch team's limit changes.\n")
	w("| Limit on the batch team | App requests succeeded | Batch requests succeeded | Requests the provider throttled |")
	w("|---|---|---|---|")
	for _, row := range r.Noisy {
		w("| %s | %d/%d (%s) | %d | %d |", row.Limit, row.AppSucceeded, row.AppRequests,
			pct(row.AppSucceeded, row.AppRequests), row.BatchSucceeded, row.ProviderThrottled)
	}

	w("\n## 3. A budget under concurrency\n")
	w("%d requests arrive at the same moment against a $%.2f daily budget. Each costs about $0.025, so the", r.Budget[0].Requests, r.Budget[0].CapUSD)
	w("budget covers 39 of them.\n")
	w("| Enforcement | Admitted | Spent | Over budget |")
	w("|---|---|---|---|")
	for _, row := range r.Budget {
		w("| %s | %d | $%.2f | $%.2f |", row.Mode, row.Admitted, row.SpentUSD, row.OverUSD)
	}

	w("\n## 4. A burst of identical requests\n")
	w("60 distinct questions at temperature 0. Each is asked 10 times at the same moment, and later 10 times")
	w("more: %d requests in all.\n", r.Cache[0].Requests)
	w("| Configuration | Provider calls | Spent | Saved |")
	w("|---|---|---|---|")
	for _, row := range r.Cache {
		w("| %s | %d | $%.2f | $%.2f |", row.Config, row.ProviderCalls, row.SpentUSD, row.SavedUSD)
	}

	w("\n## 5. Callers that hang up\n")
	w("%d callers each start a streamed answer of 400 tokens and disconnect after reading 50.\n", r.Cancel[0].Streams)
	w("| When the caller leaves | Tokens read | Tokens the provider generated | Billed |")
	w("|---|---|---|---|")
	for _, row := range r.Cancel {
		w("| %s | %d | %d | $%.2f |", row.Config, row.TokensRead, row.TokensGenerated, row.BilledUSD)
	}

	o := r.Overhead
	w("\n## 6. Overhead\n")
	w("%d sequential requests to a provider that answers instantly, direct and through the gateway with every", o.Requests)
	w("feature on and the ledger written to disk. Loopback on a laptop; the order of magnitude is the point.\n")
	w("| Path | p50 | p99 |")
	w("|---|---|---|")
	w("| direct to the provider | %.2f ms | %.2f ms |", o.DirectP50MS, o.DirectP99MS)
	w("| through the gateway | %.2f ms | %.2f ms |", o.GatewayP50MS, o.GatewayP99MS)
	w("\nThe gateway adds %.2f ms at the median.", o.AddedP50MS)
	return b.String()
}

// svg draws one pair of bars per experiment: the protection off, then on.
func svg(r Results) string {
	type pair struct {
		title, unit       string
		offLabel, onLabel string
		off, on           float64
		format            string
	}
	pairs := []pair{
		{"Provider outage", "requests failed", "one provider, no gateway", "failover and circuit breaker",
			float64(r.Outage[0].Requests - r.Outage[0].Succeeded), float64(r.Outage[2].Requests - r.Outage[2].Succeeded), "%.0f"},
		{"Noisy neighbour", "of the app's requests failed", "request-rate limit", "token-rate limit",
			100 * float64(r.Noisy[1].AppRequests-r.Noisy[1].AppSucceeded) / float64(max(1, r.Noisy[1].AppRequests)),
			100 * float64(r.Noisy[2].AppRequests-r.Noisy[2].AppSucceeded) / float64(max(1, r.Noisy[2].AppRequests)), "%.0f%%"},
		{"Budget of $1.00", "spent over budget", "check, then spend", "reserve, then settle", r.Budget[0].OverUSD, r.Budget[1].OverUSD, "$%.2f"},
		{"Burst of identical requests", "provider calls", "cache", "cache and coalescing",
			float64(r.Cache[1].ProviderCalls), float64(r.Cache[2].ProviderCalls), "%.0f"},
		{"Callers hang up mid-stream", "tokens generated", "keep reading", "cancel upstream",
			float64(r.Cancel[0].TokensGenerated), float64(r.Cancel[1].TokensGenerated), "%.0f"},
	}
	const width, left, barMax, rowH = 880, 250, 380, 84
	height := 64 + rowH*len(pairs)
	const orange, green, ink, muted = "#D55E00", "#009E73", "#1f2328", "#57606a"
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" role="img" aria-label="Five experiments, each with a protection off and then on">`+"\n", width, height, width, height)
	fmt.Fprintf(&b, `<style>text{font-family:-apple-system,'Segoe UI',Helvetica,Arial,sans-serif;fill:%s}.t{font-size:15px;font-weight:600}.h{font-size:13px;font-weight:600}.s{font-size:12px;fill:%s}.v{font-size:12.5px;font-weight:600}</style>`+"\n", ink, muted)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" rx="10" fill="#ffffff"/>`+"\n", width, height)
	fmt.Fprintf(&b, `<text x="24" y="30" class="t">What each protection is worth: the same load with it off and on</text>`+"\n")
	for i, p := range pairs {
		y := 56 + i*rowH
		scale := max(p.off, p.on, 1e-9)
		fmt.Fprintf(&b, `<text x="24" y="%d" class="h">%s</text>`+"\n", y+22, p.title)
		fmt.Fprintf(&b, `<text x="24" y="%d" class="s">%s</text>`+"\n", y+40, p.unit)
		for j, bar := range []struct {
			label, colour string
			value         float64
		}{{p.offLabel, orange, p.off}, {p.onLabel, green, p.on}} {
			by := y + 6 + j*28
			bw := max(2, barMax*bar.value/scale)
			fmt.Fprintf(&b, `<rect x="%d" y="%d" width="%.1f" height="20" rx="3" fill="%s"/>`+"\n", left, by, bw, bar.colour)
			fmt.Fprintf(&b, `<text x="%.1f" y="%d" class="v">`+p.format+`</text>`+"\n", float64(left)+bw+8, by+15, bar.value)
			fmt.Fprintf(&b, `<text x="%.1f" y="%d" class="s">%s</text>`+"\n", float64(left)+bw+70, by+15, bar.label)
		}
	}
	b.WriteString("</svg>\n")
	return b.String()
}
