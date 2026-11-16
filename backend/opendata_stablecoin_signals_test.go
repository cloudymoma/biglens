package main

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
)

// sigBps is a numeric raw reading for the sampled-policy tests.
func sigBps(dev float64, thr [4]float64) stableRaw {
	v := math.Abs(dev)
	return stableRaw{Level: stableLevelFor(v, thr), Value: &v, Cap: stableLevelCritical}
}

func TestStableLevelForBoundaries(t *testing.T) {
	for _, c := range []struct {
		dev  float64
		want int
	}{{0, 0}, {29.99, 0}, {30, 1}, {(1.003 - 1) * 1e4, 1}, {99.99, 1}, {100, 2}, {299.99, 2}, {300, 3}, {1947, 3}} {
		if got := stableLevelFor(c.dev, stableS1Thr); got != c.want {
			t.Errorf("S1 level(%v bps) = %d, want %d", c.dev, got, c.want)
		}
	}
	for _, c := range []struct {
		disp float64
		want int
	}{{24.99, 0}, {25, 1}, {99.99, 1}, {100, 2}, {5000, 2}} {
		if got := stableLevelFor(c.disp, stableS2Thr); got != c.want {
			t.Errorf("S2 level(%v bps) = %d, want %d", c.disp, got, c.want)
		}
	}
}

func TestStableS1Raw(t *testing.T) {
	for _, c := range []struct {
		dev  float64
		want int
	}{{-11, 0}, {-30, 1}, {30, 1}, {-100, 2}, {-389, 3}} {
		p := StablePeg{Asset: "usdt", Numeraire: "USD", State: "ok", Consensus: stableF(1 + c.dev/1e4), DevBps: stableF(c.dev)}
		if r := stableS1Raw(p); r.Level != c.want || r.Value == nil || math.Abs(*r.Value-math.Abs(c.dev)) > 1e-9 {
			t.Errorf("S1(%v bps) = level %d value %v, want %d", c.dev, r.Level, r.Value, c.want)
		}
	}
	// Fewer than 2 distinct venues: no consensus, so S1 is unknown (§6.2 S13).
	single := StablePeg{Asset: "usdt", Numeraire: "USD", State: "single_venue", SingleVenuePrice: stableF(0.9)}
	if r := stableS1Raw(single); r.Level != stableLevelUnknown || !strings.Contains(r.Reason, "2 distinct venues") {
		t.Errorf("single venue S1 = %d %q, want unknown (fewer than 2 distinct venues)", r.Level, r.Reason)
	}

	// Immediate critical: 2 included venues each ≥ 500 bps off in one sample.
	mk := func(asset string, mids map[string]float64) StablePeg {
		p := StablePeg{Asset: asset, Numeraire: "USD", AsOf: "2026-10-20T12:00:00Z"}
		for _, v := range []string{"bitstamp", "coinbase", "kraken"} {
			if m, ok := mids[v]; ok {
				p.Quotes = append(p.Quotes, StableQuote{Venue: v, Pair: v, Kind: "direct", Mid: stableF(m), VolUSD: stableF(1e6), Included: true})
			}
		}
		stableFinishPeg(&p)
		return p
	}
	if r := stableS1Raw(mk("usdc", map[string]float64{"kraken": 0.95, "bitstamp": 0.9495, "coinbase": 0.999})); !r.Immediate {
		t.Errorf("two venues ≥ 500 bps off: immediate = false, want true (inputs %v)", r.Inputs)
	}
	if r := stableS1Raw(mk("usdc", map[string]float64{"kraken": 0.94, "bitstamp": 0.999, "coinbase": 0.9995})); r.Immediate {
		t.Error("one venue ≥ 500 bps off: immediate = true, want false")
	}
	if r := stableS1Raw(mk("usdc", map[string]float64{"kraken": 0.9501, "bitstamp": 0.95})); r.Immediate {
		t.Error("499 and 500 bps: immediate = true, want false (each venue must be ≥ 500 bps off)")
	}

	// EURC is capped at warning without a second direct EUR venue (§5.3).
	f, tr := false, true
	eurc := StablePeg{Asset: "eurc", Numeraire: "EUR", State: "ok", Consensus: stableF(0.95), DevBps: stableF(-500), SecondDirectEURVenue: &f}
	if r := stableS1Raw(eurc); r.Level != stableLevelWarning || r.Cap != stableLevelWarning {
		t.Errorf("EURC without a second direct venue: level %d cap %d, want warning/warning", r.Level, r.Cap)
	}
	eurc.SecondDirectEURVenue = &tr
	if r := stableS1Raw(eurc); r.Level != stableLevelCritical || r.Cap != stableLevelCritical {
		t.Errorf("EURC with a second direct venue: level %d cap %d, want critical/critical", r.Level, r.Cap)
	}
}

func TestStableSampledPolicy(t *testing.T) {
	thr := stableS1Thr
	at := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	var h stableHyst
	step := func(dev float64) string {
		t.Helper()
		at = at.Add(5 * time.Minute)
		var st string
		h, st, _ = stableSampledStep(h, sigBps(dev, thr), thr, at)
		return st
	}
	expect := func(label string, devs []float64, want []string) {
		t.Helper()
		for i, d := range devs {
			if got := step(d); got != want[i] {
				t.Fatalf("%s: sample %d (%v bps) = %s, want %s", label, i+1, d, got, want[i])
			}
		}
	}
	rep := func(v float64, n int) []float64 {
		out := make([]float64, n)
		for i := range out {
			out[i] = v
		}
		return out
	}
	reps := func(s string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = s
		}
		return out
	}
	expect("warming up", []float64{10, 10, 10}, []string{"unknown", "unknown", "normal"})
	expect("enter watch after 3", []float64{35, 35, 35}, []string{"normal", "normal", "watch"})
	expect("enter warning after 3", []float64{150, 150, 150}, []string{"watch", "watch", "warning"})
	// Step down only after 12 consecutive samples below 80% of the level's
	// threshold (80 bps for warning), one level at a time.
	expect("warning holds 11", rep(50, 11), reps("warning", 11))
	expect("warning → watch on the 12th", []float64{50}, []string{"watch"})
	// 25 bps is below watch (30) but not below 80% of it (24): no step down.
	expect("hysteresis band", rep(25, 20), reps("watch", 20))
	// A sample at or above 80% restarts the count.
	expect("interrupted", append(append(rep(10, 11), 26), rep(10, 11)...), reps("watch", 23))
	expect("watch → normal on the 12th", []float64{10}, []string{"normal"})
	// From critical: three steps of 12 samples each.
	expect("enter critical", []float64{350, 350, 350}, []string{"normal", "normal", "critical"})
	expect("critical holds", rep(200, 11), reps("critical", 11))
	expect("critical → warning", []float64{200}, []string{"warning"})
	expect("warning → watch", rep(70, 12), append(reps("warning", 11), "watch"))
	expect("watch → normal", rep(10, 12), append(reps("watch", 11), "normal"))
	// From normal, 3 consecutive samples at or above warning enter warning
	// even when one of them was below critical; critical needs its own 3.
	expect("mixed levels", []float64{350, 150, 350, 350}, []string{"normal", "normal", "warning", "warning"})
	expect("critical on 3 at critical", []float64{350}, []string{"critical"})
}

func TestStableSampledUnknownGapImmediate(t *testing.T) {
	thr := stableS1Thr
	t0 := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	var h stableHyst
	var st, why string
	for i := 1; i <= 3; i++ {
		h, st, _ = stableSampledStep(h, sigBps(5, thr), thr, t0.Add(time.Duration(i)*5*time.Minute))
	}
	if st != "normal" {
		t.Fatalf("after 3 samples = %s, want normal", st)
	}
	// An unknown sample shows unknown with its reason and keeps the counters.
	h, st, why = stableSampledStep(h, stableRaw{Level: stableLevelUnknown, Reason: "fewer than 2 distinct venues"}, thr, t0.Add(20*time.Minute))
	if st != "unknown" || why != "fewer than 2 distinct venues" {
		t.Fatalf("unknown sample = %s %q", st, why)
	}
	h, st, _ = stableSampledStep(h, sigBps(5, thr), thr, t0.Add(25*time.Minute))
	if st != "normal" {
		t.Fatalf("known sample within 15 min of the last known = %s, want normal (resumed)", st)
	}
	// Samples more than 15 minutes apart are not consecutive: warming up.
	h, st, why = stableSampledStep(h, sigBps(5, thr), thr, t0.Add(41*time.Minute))
	if st != "unknown" || why != stableReasonWarmingUp {
		t.Fatalf("after a 16-minute gap = %s %q, want unknown (warming up)", st, why)
	}
	// Immediate critical is not delayed, not even while warming up.
	imm := sigBps(520, thr)
	imm.Immediate = true
	if _, st, _ = stableSampledStep(stableHyst{}, imm, thr, t0); st != "critical" {
		t.Errorf("immediate critical on the first sample = %s, want critical", st)
	}
	// EURC's cap applies to the immediate path too.
	imm.Cap, imm.Level = stableLevelWarning, stableLevelWarning
	if _, st, _ = stableSampledStep(stableHyst{}, imm, thr, t0); st != "warning" {
		t.Errorf("capped immediate critical = %s, want warning", st)
	}
	// Categorical signals (S13) step down after 12 samples below the level.
	var c stableHyst
	cat := func(lvl int, i int) string {
		var s string
		c, s, _ = stableSampledStep(c, stableRaw{Level: lvl, Cap: stableLevelCritical}, [4]float64{}, t0.Add(time.Duration(i)*5*time.Minute))
		return s
	}
	for i := 1; i <= 3; i++ {
		st = cat(stableLevelWatch, i)
	}
	if st != "watch" {
		t.Fatalf("S13 after 3 watch samples = %s", st)
	}
	for i := 4; i <= 14; i++ {
		if st = cat(stableLevelNormal, i); st != "watch" {
			t.Fatalf("S13 normal sample %d = %s, want watch (12 needed)", i-3, st)
		}
	}
	if st = cat(stableLevelNormal, 15); st != "normal" {
		t.Fatalf("S13 after 12 normal samples = %s, want normal", st)
	}
}

func TestStableConfirmPolicy(t *testing.T) {
	var h stableHyst
	var lvl int
	var ok bool
	steps := []struct {
		in, want int
		ok       bool
	}{
		{0, 0, false}, // warming up
		{0, 0, true},  // 2 samples agree
		{1, 0, true},  // a single sample does not change the state
		{0, 0, true},
		{1, 0, true},
		{1, 1, true}, // 2 consecutive samples at watch
		{2, 1, true},
		{0, 1, true}, // disagreeing samples confirm nothing
		{0, 0, true},
		{stableLevelUnknown, 0, true},
		{stableLevelUnknown, stableLevelUnknown, true},
	}
	for i, s := range steps {
		h, lvl, ok = stableConfirmStep(h, s.in)
		if lvl != s.want || ok != s.ok {
			t.Fatalf("step %d (in %d) = %d ok=%v, want %d ok=%v", i+1, s.in, lvl, ok, s.want, s.ok)
		}
	}
}

func TestStableS2S3Raw(t *testing.T) {
	p := StablePeg{Asset: "usdt", InputsUsed: 3, DispBps: stableF(25)}
	if r := stableS2Raw(p); r.Level != stableLevelWatch {
		t.Errorf("S2 25 bps with 3 inputs = %d, want watch", r.Level)
	}
	p.InputsUsed = 2
	if r := stableS2Raw(p); r.Level != stableLevelUnknown {
		t.Errorf("S2 with 2 inputs = %d, want unknown (needs ≥ 3)", r.Level)
	}
	rel := func(mid float64, included bool) StableRelativePeg {
		q := StableQuote{Venue: "uniswap", Pair: stableUniswapPair, Kind: "dex", Mid: stableF(mid), Included: included}
		if !included {
			q.ExcludeReason = "stale"
		}
		return StableRelativePeg{Pair: "USDC/USDT", Quotes: []StableQuote{q}}
	}
	// USDC priced in USDT below 1: USDC is the weaker coin.
	for _, c := range []struct {
		mid              float64
		usdt, usdc       int
		usdtVal, usdcVal float64
	}{
		{0.997, 0, 1, 0, 30},
		{0.9969, 0, 1, 0, 31},
		{1.0101, 2, 0, 101, 0},
		{1.0, 0, 0, 0, 0},
		{0.99975, 0, 0, 0, 2.5},
	} {
		ru, rc := stableS3Raw("usdt", rel(c.mid, true)), stableS3Raw("usdc", rel(c.mid, true))
		if ru.Level != c.usdt || rc.Level != c.usdc || math.Abs(*ru.Value-c.usdtVal) > 1e-6 || math.Abs(*rc.Value-c.usdcVal) > 1e-6 {
			t.Errorf("S3 uniswap %v: usdt %d (%v) usdc %d (%v), want %d (%v) / %d (%v)", c.mid, ru.Level, *ru.Value, rc.Level, *rc.Value,
				c.usdt, c.usdtVal, c.usdc, c.usdcVal)
		}
	}
	if r := stableS3Raw("usdc", rel(0.99, false)); r.Level != stableLevelUnknown {
		t.Errorf("S3 with an excluded pool price = %d, want unknown", r.Level)
	}
	if r := stableS3Raw("eurc", rel(0.99, true)); !r.NA {
		t.Error("S3 for EURC: want n/a (no EURC pool in v1)")
	}
}

// sigFlow is a daily series starting 2024-01-01.
func sigFlow(vals ...float64) stableFlowInput {
	in := stableFlowInput{Source: "aggregator"}
	d := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, v := range vals {
		in.Points = append(in.Points, stableFlowPoint{Day: d.AddDate(0, 0, i).Format(time.DateOnly), Value: v})
	}
	if len(vals) > 0 {
		in.Now = d.AddDate(0, 0, len(vals)-1)
	}
	return in
}

func TestStableS4Raw(t *testing.T) {
	base := func(n int) []float64 {
		out := make([]float64, n)
		for i := range out {
			out[i] = 100
		}
		return out
	}
	for _, c := range []struct {
		name string
		in   stableFlowInput
		want int
	}{
		{"−0.5% sustained (24h, inclusive)", sigFlow(append(base(9), 99.5, 99.5)...), stableLevelWatch},
		{"−0.49%", sigFlow(append(base(9), 99.51, 99.51)...), stableLevelNormal},
		{"−1%", sigFlow(append(base(9), 99, 99)...), stableLevelWarning},
		{"−3%", sigFlow(append(base(9), 97, 97)...), stableLevelCritical},
		{"one-day glitch removed", sigFlow(append(base(9), 90, 100, 100)...), stableLevelNormal},
		{"glitch day itself", sigFlow(append(base(9), 90)...), stableLevelNormal},
		{"mints are informational", sigFlow(append(base(9), 110, 110)...), stableLevelNormal},
		// 7d only: −0.3% a day for 9 days (24h −0.3%, 7d ≈ −2.08%).
		{"7d watch", sigFlow(100, 100, 100, 99.7, 99.4009, 99.1027, 98.8054, 98.5090, 98.2134, 97.9188, 97.6250, 97.3322), stableLevelWatch},
	} {
		if r := stableS4Raw(c.in); r.Level != c.want {
			t.Errorf("S4 %s = %d (inputs %v), want %d", c.name, r.Level, r.Inputs, c.want)
		}
	}
	if r := stableS4Raw(sigFlow(100, 100, 99)); r.Level != stableLevelUnknown || r.Reason != stableReasonWarmingUp {
		t.Errorf("S4 with 3 points = %d %q, want unknown (warming up)", r.Level, r.Reason)
	}
	gappy := sigFlow(100, 100, 100, 100, 100, 100)
	gappy.Points[5].Day = "2024-03-01" // neither d−1 nor d−7 has a median
	gappy.Now = time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	if r := stableS4Raw(gappy); r.Level != stableLevelUnknown {
		t.Errorf("S4 with no median at d−1 or d−7 = %d, want unknown", r.Level)
	}

	// M1: Circle stopping on 2026-09-11, evaluated on 2026-10-21, must be
	// rejected by stableFlowCovers and return unknown ("supply data stale")
	// from stableS4Raw.
	evalNow := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	var circleStopped []stableFlowPoint
	for i := 0; i < 10; i++ {
		d := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format(time.DateOnly)
		circleStopped = append(circleStopped, stableFlowPoint{Day: d, Value: 35e9})
	}
	if stableFlowCovers(circleStopped, stableS4IssuerMinDays, evalNow) {
		t.Error("stableFlowCovers with Circle stopped on 2026-09-11 at 2026-10-21 = true, want false")
	}
	if r := stableS4Raw(stableFlowInput{Source: "issuer", Points: circleStopped, Now: evalNow}); r.Level != stableLevelUnknown || r.Reason != "supply data stale" {
		t.Errorf("S4 with Circle stopped on 2026-09-11 at 2026-10-21 = level %d reason %q, want unknown \"supply data stale\"", r.Level, r.Reason)
	}
	// Boundary: newest day 2 UTC days old (2026-10-19 at 2026-10-21) is fresh; 3 UTC days old (2026-10-18) is stale.
	var fresh2d, stale3d []stableFlowPoint
	for i := 0; i < 10; i++ {
		fresh2d = append(fresh2d, stableFlowPoint{Day: time.Date(2026, 10, 10, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format(time.DateOnly), Value: 100})
		stale3d = append(stale3d, stableFlowPoint{Day: time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format(time.DateOnly), Value: 100})
	}
	if !stableFlowCovers(fresh2d, stableS4IssuerMinDays, evalNow) {
		t.Error("stableFlowCovers with newest day 2 UTC days old = false, want true")
	}
	if r := stableS4Raw(stableFlowInput{Source: "issuer", Points: fresh2d, Now: evalNow}); r.Level != stableLevelNormal {
		t.Errorf("S4 with newest day 2 UTC days old = level %d reason %q, want normal", r.Level, r.Reason)
	}
	if stableFlowCovers(stale3d, stableS4IssuerMinDays, evalNow) {
		t.Error("stableFlowCovers with newest day 3 UTC days old = true, want false")
	}
	if r := stableS4Raw(stableFlowInput{Source: "issuer", Points: stale3d, Now: evalNow}); r.Level != stableLevelUnknown || r.Reason != "supply data stale" {
		t.Errorf("S4 with newest day 3 UTC days old = level %d reason %q, want unknown \"supply data stale\"", r.Level, r.Reason)
	}
}

func TestStableS5Raw(t *testing.T) {
	for _, c := range []struct {
		cov  float64
		want int
	}{{1.0302, 0}, {1.0100, 0}, {1.0099, 1}, {1.0000, 1}, {0.9999, 3}} {
		tp := &StableTetherPoint{Coverage: stableF(c.cov)}
		if r := stableS5Raw("usdt", tp); r.Level != c.want {
			t.Errorf("S5 coverage %v = %d, want %d", c.cov, r.Level, c.want)
		}
	}
	if r := stableS5Raw("usdt", nil); r.Level != stableLevelUnknown {
		t.Error("S5 without a Tether snapshot: want unknown")
	}
	if r := stableS5Raw("usdc", &StableTetherPoint{Coverage: stableF(1)}); !r.NA {
		t.Error("S5 for USDC: want n/a (S6 governs)")
	}
}

func TestStableS6Raw(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	day := func(n int) string { return now.AddDate(0, 0, -n).Format(time.DateOnly) }
	// att is a report whose period ended n days ago and was published lag
	// days after that.
	att := func(n, lag int) stableAttestation {
		pe := now.AddDate(0, 0, -n)
		return stableAttestation{PeriodEnd: pe.Format(time.DateOnly), Published: pe.AddDate(0, 0, lag).Format(time.DateOnly), Firm: "Firm",
			Type: "attestation", URL: "https://example.com/a.pdf"}
	}
	// history lists reports every cadence days before the latest one (age
	// days old), published with the given lags (newest first).
	history := func(age, cadence int, lags ...int) []stableAttestation {
		var out []stableAttestation
		for i, lag := range lags {
			out = append(out, att(age+cadence*i, lag))
		}
		return out
	}
	usdcLags := []int{29, 27, 29, 31, 28, 29, 28, 27} // USDC Aug..Jan 2026: p90 (nearest rank) 31
	usdtLags := []int{31, 30, 30, 31}                 // USDT Q2 2026..Q3 2025: p90 31
	checked := day(3)
	monthly := func(age int) stableAssetFacts {
		return stableAssetFacts{CadenceDays: 30, Attestations: history(age, 30, usdcLags...), AttestationsChecked: checked}
	}
	quarterly := func(age int) stableAssetFacts {
		return stableAssetFacts{CadenceDays: 90, Attestations: history(age, 91, usdtLags...), AttestationsChecked: checked}
	}
	fewMonthly := func(age int) stableAssetFacts {
		return stableAssetFacts{CadenceDays: 30, Attestations: history(age, 30, 28, 29), AttestationsChecked: checked}
	}
	fewQuarterly := func(age int) stableAssetFacts {
		return stableAssetFacts{CadenceDays: 90, Attestations: history(age, 91, 30), AttestationsChecked: checked}
	}
	for _, c := range []struct {
		name    string
		f       stableAssetFacts
		want    int
		stale   bool
		reason  string
		summary string
		method  string
		watchAt int
	}{
		// Data-driven: cadence 30 + p90 lag 31 + 7 = 68 days; warning after 98.
		{"monthly 68 d", monthly(68), 0, false, "", "latest attestation recorded by biglens", "data-driven", 68},
		{"monthly 69 d", monthly(69), 1, false, "", "", "data-driven", 68},
		{"monthly 98 d", monthly(98), 1, false, "", "", "data-driven", 68},
		{"monthly 99 d", monthly(99), 2, false, "", "", "data-driven", 68},
		// Quarterly: 90 + 31 + 7 = 128 days; warning after 158.
		{"quarterly 128 d", quarterly(128), 0, false, "", "", "data-driven", 128},
		{"quarterly 129 d", quarterly(129), 1, false, "", "", "data-driven", 128},
		{"quarterly 158 d", quarterly(158), 1, false, "", "", "data-driven", 128},
		{"quarterly 159 d", quarterly(159), 2, false, "", "", "data-driven", 128},
		// Fewer than 3 reports: the fixed fallbacks (monthly 65 / 95, quarterly 150 / 180).
		{"fallback monthly 65 d", fewMonthly(65), 0, false, "", "", "fallback", 65},
		{"fallback monthly 66 d", fewMonthly(66), 1, false, "", "", "fallback", 65},
		{"fallback monthly 95 d", fewMonthly(95), 1, false, "", "", "fallback", 65},
		{"fallback monthly 96 d", fewMonthly(96), 2, false, "", "", "fallback", 65},
		{"fallback quarterly 150 d", fewQuarterly(150), 0, false, "", "", "fallback", 150},
		{"fallback quarterly 151 d", fewQuarterly(151), 1, false, "", "", "fallback", 150},
		{"fallback quarterly 180 d", fewQuarterly(180), 1, false, "", "", "fallback", 150},
		{"fallback quarterly 181 d", fewQuarterly(181), 2, false, "", "", "fallback", 150},
		{"the latest counts", stableAssetFacts{CadenceDays: 30, Attestations: []stableAttestation{att(80, 28), att(20, 28)}}, 0, false, "", "", "fallback", 65},
		// Over the threshold and not checked within 14 days: S6 unknown, S13 reports stale facts.
		{"stale facts", stableAssetFacts{CadenceDays: 30, Attestations: history(70, 30, usdcLags...), AttestationsChecked: day(15)},
			stableLevelUnknown, true, "curated facts may be stale", "", "", 0},
		{"never checked", stableAssetFacts{CadenceDays: 30, Attestations: history(70, 30, usdcLags...)}, stableLevelUnknown, true,
			"curated facts may be stale", "", "", 0},
		{"no attestation", stableAssetFacts{Status: stableFactsUnknown}, stableLevelUnknown, false, "no attestation recorded", "", "", 0},
		{"annual cadence without history", stableAssetFacts{CadenceDays: 365, Attestations: []stableAttestation{att(10, 30)}}, stableLevelUnknown,
			false, "no fallback", "", "", 0},
	} {
		r, stale := stableS6Raw(c.f, now)
		if r.Level != c.want || stale != c.stale || (c.reason != "" && !strings.Contains(r.Reason, c.reason)) ||
			(c.summary != "" && !strings.Contains(strings.ToLower(r.Summary), c.summary)) {
			t.Errorf("S6 %s = level %d stale %v reason %q summary %q, want %d %v %q %q", c.name, r.Level, stale, r.Reason, r.Summary, c.want, c.stale, c.reason, c.summary)
		}
		if c.method != "" && (r.Inputs["threshold_method"] != c.method || r.Inputs["watch_after_days"] != c.watchAt ||
			r.Inputs["warning_after_days"] != c.watchAt+30) {
			t.Errorf("S6 %s inputs = %v, want method %s, watch after %d, warning after %d", c.name, r.Inputs, c.method, c.watchAt, c.watchAt+30)
		}
	}
	short := att(10, 20)
	short.ReservesNative, short.LiabilitiesNative = "99.5", "100"
	if r, _ := stableS6Raw(stableAssetFacts{CadenceDays: 30, Attestations: []stableAttestation{short}}, now); r.Level != stableLevelWarning {
		t.Errorf("S6 reserves < liabilities = %d, want warning", r.Level)
	}
}

// Circle publishes about 28 days after month-end. With the curated facts the
// October reports are not out yet on 2026-11-16, and USDC and EURC must not
// go to watch while Circle is on its usual schedule: the September reports
// (period end 2026-09-30) stay inside the data-driven limit of 68 days
// through 2026-12-07.
func TestStableS6CircleBeforePublication(t *testing.T) {
	facts := loadStableFacts("", nil)
	for _, asset := range []string{"usdc", "eurc"} {
		f := facts.Assets[asset]
		for d := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC); !d.After(time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)); d = d.AddDate(0, 0, 1) {
			r, stale := stableS6Raw(f, d)
			if r.Level != stableLevelNormal || stale {
				t.Fatalf("%s S6 on %s = level %d (%s), stale %v; want normal before the October report is due", asset, d.Format(time.DateOnly),
					r.Level, r.Reason, stale)
			}
		}
		// A report still missing on 2026-12-08 is over the limit; the last
		// maintainer check (2026-11-16) is then older than 14 days, so S6 is
		// unknown and S13 says the curated facts may be stale.
		if r, stale := stableS6Raw(f, time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)); r.Level != stableLevelUnknown || !stale {
			t.Errorf("%s S6 on 2026-12-08 = level %d stale %v, want unknown with stale facts", asset, r.Level, stale)
		}
	}
}

// sigBaseline returns confirmed control states for every monitored field of
// an asset.
func sigBaseline(asset string) map[string]stableControlState {
	out := map[string]stableControlState{}
	for _, d := range stableControlDeployments {
		if d.Asset != asset {
			continue
		}
		for _, f := range stableControlFields[d.Kind] {
			v := "0x00000000000000000000000000000000000000aa"
			switch f.Kind {
			case "bool":
				v = "false"
			case "authority":
				v = "Auth1111111111111111111111111111111111111111"
			}
			out[asset+"|"+d.Chain+"|"+f.Name] = stableControlState{Asset: asset, Chain: d.Chain, Field: f.Name, Value: &v, Baseline: true,
				LastSeen: time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)}
		}
	}
	return out
}

func TestStableS8Raw(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	states := sigBaseline("usdc")
	if r := stableS8Raw("usdc", states, nil, true, now); r.Level != stableLevelNormal {
		t.Errorf("S8 baselined, no changes = %d %q, want normal", r.Level, r.Reason)
	}
	// M2: one TRON field failing for 7 hours (> 6h = 3 × 2h controls interval) -> unknown, listing the stale field in the summary.
	usdtStale := sigBaseline("usdt")
	tronOwner := usdtStale["usdt|tron|owner"]
	tronOwner.LastSeen = now.Add(-7 * time.Hour)
	usdtStale["usdt|tron|owner"] = tronOwner
	if r := stableS8Raw("usdt", usdtStale, nil, true, now); r.Level != stableLevelUnknown || !strings.Contains(r.Summary, "tron.owner") {
		t.Errorf("S8 with tron.owner 7h old = level %d summary %q reason %q, want unknown listing tron.owner in summary", r.Level, r.Summary, r.Reason)
	}
	if r := stableS8Raw("usdc", states, nil, false, now); r.Level != stableLevelUnknown {
		t.Error("S8 with rpc_controls off: want unknown")
	}
	partial := sigBaseline("usdc")
	delete(partial, "usdc|base|pauser")
	if r := stableS8Raw("usdc", partial, nil, true, now); r.Level != stableLevelUnknown || !strings.Contains(r.Reason, "base.pauser") {
		t.Errorf("S8 with an unbaselined field = %d %q, want unknown naming base.pauser", r.Level, r.Reason)
	}
	paused := sigBaseline("usdc")
	tv := "true"
	st := paused["usdc|arb|paused"]
	st.Value = &tv
	paused["usdc|arb|paused"] = st
	if r := stableS8Raw("usdc", paused, nil, true, now); r.Level != stableLevelCritical {
		t.Errorf("S8 paused = %d, want critical", r.Level)
	}
	ev := func(field string, ago time.Duration) stableControlEvent {
		return stableControlEvent{DetectedAt: now.Add(-ago), Asset: "usdc", Chain: "eth", Field: field, Old: "0xa", New: "0xb"}
	}
	for _, c := range []struct {
		name string
		evs  []stableControlEvent
		want string
	}{
		{"implementation changed 2 d ago", []stableControlEvent{ev("implementation", 48*time.Hour)}, stableStateWarning},
		{"master minter changed 6.9 d ago", []stableControlEvent{ev("master_minter", 166*time.Hour)}, stableStateWarning},
		{"owner changed 8 d ago", []stableControlEvent{ev("owner", 8*24*time.Hour)}, stableStateNormal},
		{"rescuer changed 1 d ago", []stableControlEvent{ev("rescuer", 24*time.Hour)}, stableStateInfo},
		{"other asset", []stableControlEvent{{DetectedAt: now, Asset: "eurc", Chain: "eth", Field: "owner"}}, stableStateNormal},
	} {
		if got, _ := stableRawState(stableS8Raw("usdc", states, c.evs, true, now)); got != c.want {
			t.Errorf("S8 %s = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestStableS10S11Raw(t *testing.T) {
	row := func(chain, tier string, issuer, onchain *float64, share *float64) StableSupplyRow {
		return StableSupplyRow{Chain: chain, ChainLabel: chain, Tier: tier, Verified: tier != "", IssuerCirculatingNative: issuer,
			OnchainTotalNative: onchain, IssuerSharePct: share}
	}
	a := &StableSupplyAsset{Asset: "usdc", Chains: []StableSupplyRow{
		row("eth", "native", stableF(48e9), stableF(49e9), stableF(66.5)),
		row("arb", "native", stableF(2.6e9), stableF(2.7e9), stableF(3.6)),
		row("arb.bridged", "bridged", nil, stableF(0.1e9), nil),
		row("hyperliquid", "", stableF(6.6e9), nil, stableF(9.1)),
	}}
	r := stableS10Raw(a)
	if st, _ := stableRawState(r); st != stableStateInfo || !strings.Contains(r.Summary, "eth") {
		t.Errorf("S10 bridged ≈ 0.2%% = %s %q, want info with the largest chain", st, r.Summary)
	}
	a.Chains[2].OnchainTotalNative = stableF(6e9) // 6 / (48 + 2.6 + 6) = 10.6%
	if r := stableS10Raw(a); r.Level != stableLevelWatch {
		t.Errorf("S10 bridged ≈ 10.6%% = %d, want watch", r.Level)
	}
	if r := stableS10Raw(nil); r.Level != stableLevelUnknown {
		t.Error("S10 without supply: want unknown")
	}

	reg := func(status string) stableAssetFacts {
		return stableAssetFacts{Regulatory: []stableRegulatory{{Regime: "EU-MiCA", Status: status, Entity: "E", AsOf: "2026-10-20", SourceURL: "https://example.com"}}}
	}
	if r := stableS11Raw(reg("not_authorized")); r.Level != stableLevelWatch || !strings.Contains(r.Summary, "EU users") {
		t.Errorf("S11 MiCA not_authorized = %d %q, want watch for EU users", r.Level, r.Summary)
	}
	if st, _ := stableRawState(stableS11Raw(reg("authorized"))); st != stableStateInfo {
		t.Errorf("S11 MiCA authorized = %s, want info", st)
	}
	for _, f := range []stableAssetFacts{reg("unknown"), {Status: stableFactsUnknown}, {}} {
		if r := stableS11Raw(f); r.Level != stableLevelUnknown {
			t.Errorf("S11 %+v = %d, want unknown", f, r.Level)
		}
	}
}

func TestStableS12Raw(t *testing.T) {
	a := StableSupplyAsset{Asset: "usdc"}
	a.Reconcile.Aggregator = StableReconAggregator{DiffPct: stableF(0.19)}
	if r := stableS12AggRaw(a); r.Level != stableLevelNormal {
		t.Errorf("S12 aggregator +0.19%% = %d, want normal", r.Level)
	}
	a.Reconcile.Aggregator = StableReconAggregator{DiffPct: stableF(-0.6), AboveWatch: true}
	if r := stableS12AggRaw(a); r.Level != stableLevelWatch {
		t.Errorf("S12 aggregator −0.6%% = %d, want watch", r.Level)
	}
	a.Reconcile.Aggregator = StableReconAggregator{DiffPct: stableF(2.5), AboveWatch: true, AboveWarning: true}
	if r := stableS12AggRaw(a); r.Level != stableLevelWarning {
		t.Errorf("S12 aggregator +2.5%% = %d, want warning", r.Level)
	}
	a.Reconcile.Aggregator = StableReconAggregator{SkipReason: "missing_aggregator"}
	if r := stableS12AggRaw(a); r.Level != stableLevelUnknown {
		t.Errorf("S12 aggregator skipped = %d, want unknown", r.Level)
	}
	a.Reconcile.Onchain = []StableReconOnchain{{Chain: "eth", SkipReason: "not_aligned"}}
	if r := stableS12OnchainRaw(a); r.Level != stableLevelUnknown {
		t.Errorf("S12 on-chain with no compared pair = %d, want unknown", r.Level)
	}
	a.Reconcile.Onchain = append(a.Reconcile.Onchain, StableReconOnchain{Chain: "base", ExceedsTolerance: true, ConsecutiveSamples: 1})
	if r := stableS12OnchainRaw(a); r.Level != stableLevelNormal {
		t.Errorf("S12 on-chain unconfirmed excess = %d, want normal", r.Level)
	}
	a.Reconcile.Onchain[1].Confirmed = true
	if r := stableS12OnchainRaw(a); r.Level != stableLevelWarning {
		t.Errorf("S12 on-chain confirmed excess = %d, want warning", r.Level)
	}
}

func TestStableS13Raw(t *testing.T) {
	for _, c := range []struct {
		name string
		in   stableHealthInput
		want int
	}{
		{"healthy", stableHealthInput{}, stableLevelNormal},
		{"stale source", stableHealthInput{StaleSources: []string{"circle"}}, stableLevelWatch},
		{"stalled sampler", stableHealthInput{StalledSamplers: []string{"controls"}}, stableLevelWatch},
		{"stale facts", stableHealthInput{FactsStale: true}, stableLevelWatch},
		{"tether sum", stableHealthInput{TetherSumMismatch: true}, stableLevelWatch},
		{"all venues failing", stableHealthInput{VenuesFailing: true, FactsStale: true}, stableLevelWarning},
	} {
		if r := stableS13Raw(c.in); r.Level != c.want {
			t.Errorf("S13 %s = %d, want %d", c.name, r.Level, c.want)
		}
	}
	mk := func(codes ...string) *stablePegResult {
		res := &stablePegResult{}
		venues := []string{"coinbase", "kraken", "bitstamp", "okx", "uniswap"}
		for i, c := range codes {
			res.Markets = append(res.Markets, StableQuote{Venue: venues[i], ExcludeReason: c, Included: c == ""})
		}
		return res
	}
	if !stableVenuesFailing(mk("timeout", "5xx", "network_error", "disabled", "")) {
		t.Error("every enabled exchange failed: want failing (Uniswap and disabled venues do not count)")
	}
	if stableVenuesFailing(mk("timeout", "stale", "5xx")) {
		t.Error("a venue answered with a stale quote: want not failing")
	}
	if stableVenuesFailing(mk("disabled", "disabled")) {
		t.Error("no venue enabled: want not failing")
	}
}

func TestStableWorstState(t *testing.T) {
	for _, c := range []struct {
		in   []string
		want string
	}{
		{[]string{"normal", "info", "n/a"}, "normal"},
		{[]string{"normal", "unknown"}, "unknown"},
		{[]string{"unknown", "watch", "info"}, "watch"},
		{[]string{"warning", "critical", "watch"}, "critical"},
		{[]string{"n/a"}, "unknown"},
		{nil, "unknown"},
	} {
		if got := stableWorstState(c.in); got != c.want {
			t.Errorf("worst(%v) = %s, want %s", c.in, got, c.want)
		}
	}
}

func TestStableSignalEngineLoadRetry(t *testing.T) {
	ctx := context.Background()
	store := newTestRiskStore(t)
	t0 := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	if err := store.saveStableSignals(ctx, []stableSignalRecord{
		{Asset: "usdt", Signal: "S1", State: stableStateWarning, Since: t0, UpdatedAt: t0, Inputs: map[string]any{}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	// Make initial load fail by renaming stable_signal_state.
	if _, err := store.db.ExecContext(ctx, `ALTER TABLE stable_signal_state RENAME TO stable_signal_state_bak`); err != nil {
		t.Fatal(err)
	}
	now := t0.Add(5 * time.Minute)
	eng := newStableSignalEngine(store, func() time.Time { return now })
	if err := eng.apply(ctx, stableSignalInputs{Now: now, Facts: loadStableFacts("", nil)}); err != nil {
		t.Fatal(err)
	}
	// Restore the table: persisted state must not have been overwritten, and the next apply must reload it.
	if _, err := store.db.ExecContext(ctx, `ALTER TABLE stable_signal_state_bak RENAME TO stable_signal_state`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	if err := eng.apply(ctx, stableSignalInputs{Now: now, Facts: loadStableFacts("", nil)}); err != nil {
		t.Fatal(err)
	}
	s1 := sigState(t, eng, "usdt", "S1")
	if s1.State != stableStateWarning || s1.Since != stableFmt(t0) {
		t.Errorf("usdt S1 after load retry = %+v, want warning since %s", s1, stableFmt(t0))
	}
}

func TestStableCommit4Regressions(t *testing.T) {
	ctx := context.Background()

	// 1. [S-H3] DB-first transition persistence: a transient SQLite failure during saveStableSignals
	// must NOT mutate in-memory recs or drop the transition event on the next successful apply.
	store := newTestRiskStore(t)
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	eng := newStableSignalEngine(store, func() time.Time { return now })
	facts := loadStableFacts("", nil)
	depegRes := &stablePegResult{
		AsOf: now,
		Assets: map[string]StablePeg{
			"usdt": {
				Asset: "usdt", Numeraire: "USD", AsOf: stableFmt(now), VenuesUsed: 2, InputsUsed: 2,
				Consensus: stableF(0.94), DevBps: stableF(-600), DispBps: stableF(10),
				Quotes: []StableQuote{
					{Venue: "coinbase", Included: true, Mid: stableF(0.94)},
					{Venue: "kraken", Included: true, Mid: stableF(0.94)},
				},
			},
			"usdc": {Asset: "usdc", Numeraire: "USD", AsOf: stableFmt(now), VenuesUsed: 2, InputsUsed: 2, Consensus: stableF(1.0), DevBps: stableF(0)},
			"eurc": {Asset: "eurc", Numeraire: "EUR", AsOf: stableFmt(now), VenuesUsed: 2, InputsUsed: 2, Consensus: stableF(1.0), DevBps: stableF(0)},
		},
	}
	// Initial load succeeds.
	if err := eng.apply(ctx, stableSignalInputs{Now: now, Facts: facts}); err != nil {
		t.Fatal(err)
	}
	// Break stable_signal_events so saveStableSignals fails on immediate-critical transition.
	if _, err := store.db.ExecContext(ctx, `ALTER TABLE stable_signal_events RENAME TO stable_signal_events_bak`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Minute)
	depegRes.AsOf = now
	if err := eng.apply(ctx, stableSignalInputs{Now: now, Peg: depegRes, Facts: facts}); err == nil {
		t.Fatal("expected error when stable_signal_events table is missing")
	}
	if s1 := sigState(t, eng, "usdt", "S1"); s1.State == stableStateCritical {
		t.Fatalf("in-memory S1 mutated to critical despite DB commit failure: %+v", s1)
	}
	// Restore table and retry the same sample: S1 must transition to critical AND persist the event!
	if _, err := store.db.ExecContext(ctx, `ALTER TABLE stable_signal_events_bak RENAME TO stable_signal_events`); err != nil {
		t.Fatal(err)
	}
	if err := eng.apply(ctx, stableSignalInputs{Now: now, Peg: depegRes, Facts: facts}); err != nil {
		t.Fatalf("retry apply failed: %v", err)
	}
	if s1 := sigState(t, eng, "usdt", "S1"); s1.State != stableStateCritical {
		t.Fatalf("S1 after retry = %+v, want critical", s1)
	}
	evs, err := store.stableSignalEvents(ctx, "usdt", 10)
	if err != nil || len(evs) == 0 || evs[0].Signal != "S1" || evs[0].To != stableStateCritical {
		t.Fatalf("expected persisted S1 critical transition event, got evs=%+v err=%v", evs, err)
	}

	// 2. [S-H3] Stall-recovery race: recovering peg sampler clears Stalled before evaluateSignalsFrom runs.
	clock := time.Date(2026, 11, 16, 13, 0, 0, 0, time.UTC)
	svc := &stablecoinService{
		settings: StablecoinConfig{}.settings(),
		facts:    facts,
		now:      func() time.Time { return clock },
		store:    newTestRiskStore(t),
	}
	svc.health = newStableHealth(svc.settings, svc.now)
	svc.peg = newStablePegSampler(svc.settings, svc.store, stableEndpoints{}, nil, svc.now)
	svc.wireSignals()
	svc.health.recordRun("peg", stablePegTick, clock, clock.Add(stablePegTick), true)
	clock = clock.Add(4 * stablePegTick)
	svc.health.checkStalls()
	if !svc.health.sampler("peg").Stalled {
		t.Fatal("expected peg sampler stalled after 4 missed intervals")
	}
	// Simulate peg recovery firing onResult before runStablePegOnce's trailing recordRun:
	recovPeg := *depegRes
	recovPeg.AsOf = clock
	svc.peg.mu.Lock()
	svc.peg.lastResult = &recovPeg
	svc.peg.mu.Unlock()
	svc.peg.onResult(ctx)
	if s1 := sigState(t, svc.signals, "usdt", "S1"); s1.State != stableStateCritical {
		t.Fatalf("peg stall recovery suppressed S1 critical alert: got %+v", s1)
	}

	// 3. [S-H5] Whale supply events pre-filter in SQLite before LIMIT 100.
	var batch []StableSupplyEvent
	for i := 0; i < 120; i++ {
		batch = append(batch, StableSupplyEvent{
			Chain: "eth", TxHash: strings.Repeat("a", 60) + string(rune('0'+i%10)) + string(rune('0'+i/10)),
			LogIndex: int64(i), Day: "2026-11-16", TS: "2026-11-16T12:30:00Z", Asset: "usdc", Kind: "mint",
			AmountRaw: "50000000", // 50 USDC small CCTP mint
		})
	}
	batch = append(batch, StableSupplyEvent{
		Chain: "eth", TxHash: "0xwhale", LogIndex: 1, Day: "2026-11-15", TS: "2026-11-15T08:00:00Z",
		Asset: "usdt", Kind: "issue", AmountRaw: "500000000000000", // 500M USDT
	})
	if err := svc.store.insertStableSupplyEvents(ctx, batch); err != nil {
		t.Fatal(err)
	}
	whaleEvs := svc.bqSupplyEvents(ctx, map[string]bool{"usdt": true, "usdc": true}, clock)
	if len(whaleEvs) != 1 || whaleEvs[0].Asset != "usdt" {
		t.Fatalf("bqSupplyEvents dropped $500M mint behind 120 small mints: got %+v", whaleEvs)
	}

	// 4. [S-M2] Duplicate canonical chain ("Optimism" + "OP Mainnet" -> "op") sums instead of overwriting.
	c1, c2 := 120_000_000.0, 5_000.0
	assetView := buildStableSupplyAsset(stableCoreAssets[1], stableSupplyInputs{
		Llama: stableResult[llamaStableSnapshot]{
			Has: true, AsOf: clock,
			Value: llamaStableSnapshot{
				FetchedAt: clock,
				Assets: []llamaAsset{{
					LlamaID: "2", Symbol: "USDC", CirculatingNative: stableF(c1 + c2),
					Chains: []llamaChain{
						{Chain: "Optimism", CurrentNative: &c1},
						{Chain: "OP Mainnet", CurrentNative: &c2},
					},
				}},
			},
		},
	})
	var opAgg *float64
	for _, ch := range assetView.Chains {
		if ch.Chain == "op" {
			opAgg = ch.AggregatorCirculatingNative
		}
	}
	if opAgg == nil || math.Abs(*opAgg-(c1+c2)) > 1e-6 {
		t.Fatalf("canonical op aggregator supply = %v, want %v", opAgg, c1+c2)
	}

	// 5. [S-M3] stale3x after 72h for 24h provider ("ecb") that never succeeded, and watch/warning oscillation in stableConfirmStep.
	hClock := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	ht := newStableHealth(StablecoinConfig{}.settings(), func() time.Time { return hClock })
	for d := 0; d <= 4; d++ {
		hClock = time.Date(2026, 11, 10+d, 0, 0, 0, 0, time.UTC)
		ht.recordFetchAt("ecb", hClock, 10*time.Millisecond, "5xx")
	}
	if !ht.stale3x("ecb") {
		t.Fatal("expected 24h provider 'ecb' with 4 days of failures and no success to be stale3x")
	}

	var ch stableHyst
	ch, _, _ = stableConfirmStep(ch, 0)
	ch, _, _ = stableConfirmStep(ch, 0) // confirmed normal (0)
	ch, _, _ = stableConfirmStep(ch, 1) // pending watch (1)
	var lvl int
	ch, lvl, _ = stableConfirmStep(ch, 2) // oscillated to warning (2) -> must confirm floor watch (1)!
	if lvl != 1 {
		t.Fatalf("oscillating watch->warning confirmed level = %d, want 1 (watch)", lvl)
	}
}
