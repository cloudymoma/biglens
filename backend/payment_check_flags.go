package main

import (
	"context"
	"errors"
	"math/big"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

type trustLevel int

const (
	trustNone trustLevel = iota
	trustLow             // sender of a genuine non-dust incoming transfer
	trustHigh            // recipient of a genuine non-dust outgoing transfer (signed by user)
)

var dustBelow = map[string]string{
	"USDT": "1",
	"USDC": "1",
	"ETH":  "0.0001",
	"TRX":  "1",
	"BTC":  "0.00001",
	"SOL":  "0.001",
}

var mimicHomoglyphs = map[rune]rune{
	'₮': 'T',
	// Cyrillic lookalikes
	'А': 'A', 'а': 'A',
	'В': 'B', 'в': 'B',
	'С': 'C', 'с': 'C',
	'Е': 'E', 'е': 'E',
	'Н': 'H', 'н': 'H',
	'І': 'I', 'і': 'I',
	'К': 'K', 'к': 'K',
	'М': 'M', 'м': 'M',
	'О': 'O', 'о': 'O',
	'Р': 'P', 'р': 'P',
	'Ѕ': 'S', 'ѕ': 'S',
	'Т': 'T', 'т': 'T',
	'У': 'Y', 'у': 'Y',
	'Х': 'X', 'х': 'X',
	'Ү': 'Y', 'ү': 'Y',
	// Greek lookalikes
	'Α': 'A', 'Β': 'B', 'Ε': 'E', 'Ζ': 'Z', 'Η': 'H',
	'Ι': 'I', 'Κ': 'K', 'Μ': 'M', 'Ν': 'N', 'Ο': 'O',
	'Ρ': 'P', 'Τ': 'T', 'Υ': 'Y', 'Χ': 'X',
	// Lisu lookalikes (seen in on-chain counterfeit USDC/USDT symbols)
	'ꓚ': 'C', 'ꓓ': 'D', 'ꓰ': 'E', 'ꓧ': 'H', 'ꓢ': 'S', 'ꓔ': 'T', 'ꓴ': 'U',
}

// sanitizeTokenSymbol strips control and BiDi/formatting runes from untrusted
// upstream token symbols and caps display length at 24 runes.
func sanitizeTokenSymbol(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if unicode.Is(unicode.Cf, r) || unicode.IsControl(r) {
			continue
		}
		if n >= 24 {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// normalizeMimicSymbol normalizes an upstream token symbol to detect
// counterfeit tokens mimicking USDT / USDC (spec §5.4, review-2 #6).
// NFKD compatibility decomposition folds Mathematical Alphanumeric Symbols
// (including BMP Letterlike Fraktur/Double-Struck exceptions like ℭ and ℂ),
// circled/parenthesized letters, fullwidth ASCII, superscripts, and accents.
func normalizeMimicSymbol(s string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(s) {
		if unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
			continue
		}
		if mapped, ok := mimicHomoglyphs[r]; ok {
			r = mapped
		}
		b.WriteRune(unicode.ToUpper(r))
	}
	out := b.String()
	out = strings.TrimSuffix(out, ".E")
	out = strings.TrimSuffix(out, "0")
	return out
}

func lookalikeParts(raw string, fam chainFamily) (kind, first4, last4, body string, ok bool) {
	s := strings.TrimSpace(raw)
	switch fam {
	case familyEVM:
		body = strings.TrimPrefix(strings.ToLower(s), "0x")
		kind = "evm"
	case familyTron:
		body = strings.TrimPrefix(s, "T")
		kind = "tron"
	case familyBTC:
		ls := strings.ToLower(s)
		switch {
		case strings.HasPrefix(ls, "bc1q"):
			kind, body = "bc1q", ls[4:]
		case strings.HasPrefix(ls, "bc1p"):
			kind, body = "bc1p", ls[4:]
		case strings.HasPrefix(s, "1"):
			kind, body = "1", s[1:]
		case strings.HasPrefix(s, "3"):
			kind, body = "3", s[1:]
		default:
			return "", "", "", "", false
		}
	case familySol:
		kind, body = "sol", s
	default:
		return "", "", "", "", false
	}
	if len(body) < 8 {
		return "", "", "", "", false
	}
	return kind, body[:4], body[len(body)-4:], body, true
}

// lookalike reports whether addresses a and b are distinct addresses that share
// the same first 4 and last 4 characters after the chain prefix (0x for EVM,
// T for TRON, bc1q/bc1p/1/3 stripped for BTC, full string for Solana; spec §5.5, P3.1).
func lookalike(a, b string, fam chainFamily) bool {
	ka, f4a, l4a, bodyA, okA := lookalikeParts(a, fam)
	kb, f4b, l4b, bodyB, okB := lookalikeParts(b, fam)
	if !okA || !okB || ka != kb || bodyA == bodyB {
		return false
	}
	return f4a == f4b && l4a == l4b
}

type lookalikeBucketKey struct {
	kind   string
	first4 string
	last4  string
}

// lookalikeTrustIndex indexes trusted counterparties by (kind, first4, last4)
// so lookalike lookups run in O(1) instead of scanning the entire trust set.
type lookalikeTrustIndex struct {
	fam     chainFamily
	levels  map[string]trustLevel
	buckets map[lookalikeBucketKey]map[string]trustLevel
}

func newLookalikeTrustIndex(fam chainFamily) *lookalikeTrustIndex {
	return &lookalikeTrustIndex{
		fam:     fam,
		levels:  make(map[string]trustLevel),
		buckets: make(map[lookalikeBucketKey]map[string]trustLevel),
	}
}

func (idx *lookalikeTrustIndex) get(cp string) trustLevel {
	return idx.levels[cp]
}

func (idx *lookalikeTrustIndex) set(cp string, lvl trustLevel) {
	idx.levels[cp] = lvl
	if lvl <= trustNone {
		return
	}
	kind, f4, l4, body, ok := lookalikeParts(cp, idx.fam)
	if !ok {
		return
	}
	key := lookalikeBucketKey{kind: kind, first4: f4, last4: l4}
	b := idx.buckets[key]
	if b == nil {
		b = make(map[string]trustLevel, 1)
		idx.buckets[key] = b
	}
	b[body] = lvl
}

func (idx *lookalikeTrustIndex) hasLookalike(addr string, minLvl trustLevel) bool {
	kind, f4, l4, body, ok := lookalikeParts(addr, idx.fam)
	if !ok {
		return false
	}
	b := idx.buckets[lookalikeBucketKey{kind: kind, first4: f4, last4: l4}]
	for otherBody, lvl := range b {
		if lvl >= minLvl && otherBody != body {
			return true
		}
	}
	return false
}

func canonFlagAddr(addr string, fam chainFamily) string {
	s := strings.TrimSpace(addr)
	switch fam {
	case familyEVM:
		return strings.ToLower(s)
	case familyBTC:
		if strings.HasPrefix(strings.ToLower(s), "bc1") {
			return strings.ToLower(s)
		}
	}
	return s
}

func parseAmountRat(amt string) (*big.Rat, bool) {
	s := strings.TrimSpace(amt)
	if s == "" {
		return nil, false
	}
	return new(big.Rat).SetString(s)
}

func isZeroAmount(amt string) bool {
	r, ok := parseAmountRat(amt)
	return ok && r.Sign() == 0
}

func isPositiveAmount(amt string) bool {
	r, ok := parseAmountRat(amt)
	return ok && r.Sign() > 0
}

func isDustAmount(amt, asset string) bool {
	threshStr, ok := dustBelow[asset]
	if !ok {
		return false
	}
	rAmt, okAmt := parseAmountRat(amt)
	rThresh, okThresh := parseAmountRat(threshStr)
	return okAmt && okThresh && rAmt.Sign() > 0 && rAmt.Cmp(rThresh) < 0
}

const (
	maxCoInputLookalikeScan = 16
	riskPoolQueryChunkSize  = 500
)

func sameBlockTieRank(tx payTx, asset string) int {
	isOfficial := tx.TokenTier == tierNative || tx.TokenTier == tierBridged
	if isOfficial && !tx.Failed && isPositiveAmount(tx.Amount) && !isDustAmount(tx.Amount, asset) {
		if tx.Direction == "out" {
			return 0
		}
		return 1
	}
	return 2
}

// applyFlags scans txs in chronological order (oldest -> newest; tie-breaking
// by block, sub-second timestamp, genuine trust-building rank, and tx_hash,
// with unconfirmed mempool rows scanned last) to populate txs[i].Flags in place
// without mutating the order of txs (spec §5.5, P3.1).
func applyFlags(txs []payTx, asset string, fam chainFamily) {
	order := make([]int, len(txs))
	parsedTime := make([]int64, len(txs))
	tieRank := make([]int, len(txs))
	for i := range txs {
		order[i] = i
		if txs[i].sortTimeMs > 0 {
			parsedTime[i] = txs[i].sortTimeMs * int64(time.Millisecond)
		} else if t, err := time.Parse(time.RFC3339Nano, txs[i].Timestamp); err == nil {
			parsedTime[i] = t.UnixNano()
		}
		tieRank[i] = sameBlockTieRank(txs[i], asset)
	}

	sort.SliceStable(order, func(a, b int) bool {
		ia, ib := order[a], order[b]
		iaUnconf := txs[ia].Block == 0 && txs[ia].Timestamp == ""
		ibUnconf := txs[ib].Block == 0 && txs[ib].Timestamp == ""
		if iaUnconf != ibUnconf {
			return !iaUnconf
		}
		if fam == familyEVM {
			if txs[ia].Block != txs[ib].Block {
				return txs[ia].Block < txs[ib].Block
			}
			if parsedTime[ia] != parsedTime[ib] {
				return parsedTime[ia] < parsedTime[ib]
			}
			if tieRank[ia] != tieRank[ib] {
				return tieRank[ia] < tieRank[ib]
			}
			return txs[ia].TxHash < txs[ib].TxHash
		}
		if parsedTime[ia] != parsedTime[ib] {
			return parsedTime[ia] < parsedTime[ib]
		}
		if txs[ia].Block != txs[ib].Block {
			return txs[ia].Block < txs[ib].Block
		}
		if tieRank[ia] != tieRank[ib] {
			return tieRank[ia] < tieRank[ib]
		}
		return txs[ia].TxHash < txs[ib].TxHash
	})

	trust := newLookalikeTrustIndex(fam)
	tainted := make(map[string]bool)
	knownPoisoners := make(map[string]bool)
	for i := range txs {
		if slices.Contains(txs[i].CounterpartyHits, "scam_lookalikes") || slices.Contains(txs[i].Flags, "lookalike_known") {
			target := txs[i].Counterparty
			if txs[i].flaggedLookalike != "" {
				target = txs[i].flaggedLookalike
			}
			if c := canonFlagAddr(target, fam); c != "" {
				tainted[c] = true
				knownPoisoners[c] = true
			}
		}
	}

	for _, idx := range order {
		tx := &txs[idx]
		hadListed := slices.Contains(tx.Flags, "counterparty_listed")
		hadRBF := slices.Contains(tx.Flags, "rbf_signaled")
		hadDeployer := slices.Contains(tx.Flags, "counterfeit_deployer")
		flags := []string{}

		isOfficial := tx.TokenTier == tierNative || tx.TokenTier == tierBridged
		isCounterfeit := tx.TokenTier == tierCounterfeit
		zeroVal := isOfficial && !tx.Failed && isZeroAmount(tx.Amount)
		posVal := isOfficial && !tx.Failed && isPositiveAmount(tx.Amount)
		posAttempt := isOfficial && isPositiveAmount(tx.Amount)
		dustVal := isOfficial && !tx.Failed && isDustAmount(tx.Amount, asset)
		cp := canonFlagAddr(tx.Counterparty, fam)

		if tx.Failed {
			flags = append(flags, "failed")
		}
		if isCounterfeit {
			flags = append(flags, "counterfeit_token")
		}
		if zeroVal {
			flags = append(flags, "zero_value")
		}
		if tx.Direction == "in" && dustVal {
			flags = append(flags, "dust")
		}

		if cp != "" && trust.get(cp) != trustHigh {
			switch {
			case tx.Direction == "out" && posAttempt:
				if trust.hasLookalike(cp, trustLow) {
					flags = append(flags, "sent_to_lookalike")
					tainted[cp] = true
				}
			default:
				if trust.hasLookalike(cp, trustLow) {
					flags = append(flags, "lookalike")
					tainted[cp] = true
				}
			}
		}
		if tx.Direction == "in" && len(tx.InputAddresses) > 0 {
			scanInputs := tx.InputAddresses[:min(len(tx.InputAddresses), maxCoInputLookalikeScan)]
			for _, rawIn := range scanInputs {
				inp := canonFlagAddr(rawIn, fam)
				if inp == "" || inp == cp || trust.get(inp) == trustHigh {
					continue
				}
				if trust.hasLookalike(inp, trustLow) {
					if !slices.Contains(flags, "lookalike") {
						flags = append(flags, "lookalike")
						tx.flaggedLookalike = rawIn
					}
					tainted[inp] = true
				}
			}
		}

		if cp != "" && knownPoisoners[cp] {
			if !slices.Contains(flags, "lookalike_known") {
				flags = append(flags, "lookalike_known")
			}
			if tx.Direction == "out" && posAttempt && !slices.Contains(flags, "sent_to_lookalike") {
				flags = append(flags, "sent_to_lookalike")
			}
		}
		if tx.Direction == "in" {
			for _, rawIn := range tx.InputAddresses {
				inp := canonFlagAddr(rawIn, fam)
				if inp != "" && knownPoisoners[inp] {
					if !slices.Contains(flags, "lookalike_known") {
						flags = append(flags, "lookalike_known")
						if tx.flaggedLookalike == "" {
							tx.flaggedLookalike = rawIn
						}
					}
				}
			}
		}
		if hadListed && !slices.Contains(flags, "counterparty_listed") {
			flags = append(flags, "counterparty_listed")
		}
		if hadRBF && !slices.Contains(flags, "rbf_signaled") {
			flags = append(flags, "rbf_signaled")
		}
		if hadDeployer && !slices.Contains(flags, "counterfeit_deployer") {
			flags = append(flags, "counterfeit_deployer")
		}

		tx.Flags = flags

		// Update trust set with the primary counterparty only (never secondary UTXO co-inputs).
		if isOfficial && !tx.Failed && posVal && !dustVal && cp != "" && !knownPoisoners[cp] {
			switch tx.Direction {
			case "in":
				if !tainted[cp] && trust.get(cp) < trustLow {
					trust.set(cp, trustLow)
				}
			case "out":
				if !trust.hasLookalike(cp, trustHigh) {
					trust.set(cp, trustHigh)
					delete(tainted, cp)
				}
			}
		}
	}
}

func hasListedCounterpartyHit(hits []string) bool {
	for _, h := range hits {
		switch h {
		case "ofac", "mew_darklist", "stablecoin", "tron_stablecoin":
			return true
		}
	}
	return false
}

// applyFakeTokenSet re-tiers ETH token transfers whose contract is in the local
// scam_fake_tokens corpus from tierOther to tierCounterfeit (spec P2.2 #2).
func applyFakeTokenSet(ctx context.Context, store *riskStore, network string, txs []payTx) error {
	if network != "eth" {
		return nil
	}
	var candidates []string
	seen := make(map[string]bool)
	for i := range txs {
		if txs[i].TokenTier != tierOther {
			continue
		}
		c := strings.ToLower(strings.TrimSpace(txs[i].TokenContract))
		if c == "" || seen[c] {
			continue
		}
		if _, isReg := lookupRegistryToken(network, c); isReg {
			continue
		}
		seen[c] = true
		candidates = append(candidates, c)
	}
	if len(candidates) == 0 {
		return nil
	}
	if store == nil {
		return errors.New("unavailable")
	}
	fakes, err := store.fakeTokenMatches(ctx, "eth", candidates)
	if err != nil {
		return errors.New("unavailable")
	}
	for i := range txs {
		if txs[i].TokenTier != tierOther {
			continue
		}
		c := strings.ToLower(strings.TrimSpace(txs[i].TokenContract))
		if c == "" || !fakes[c] {
			continue
		}
		if _, isReg := lookupRegistryToken(network, c); isReg {
			continue
		}
		txs[i].TokenTier = tierCounterfeit
		if txs[i].Flags != nil && !slices.Contains(txs[i].Flags, "counterfeit_token") {
			txs[i].Flags = append(txs[i].Flags, "counterfeit_token")
		}
	}
	return nil
}

// applyFakeTokenDeployers flags ETH counterfeit-token transfers whose token
// was created by a known serial counterfeit deployer (scam_fake_tokens.creator
// found in scam_fake_token_deployers). Token contracts are chain-specific and
// both corpora come from Ethereum, so other networks are skipped.
func applyFakeTokenDeployers(ctx context.Context, store *riskStore, network string, txs []payTx) error {
	if network != "eth" {
		return nil
	}
	tokenOf := func(tx payTx) string { return strings.ToLower(strings.TrimSpace(tx.TokenContract)) }
	seen := map[string]bool{}
	var contracts []string
	for _, tx := range txs {
		if c := tokenOf(tx); tx.TokenTier == tierCounterfeit && c != "" && !seen[c] {
			seen[c] = true
			contracts = append(contracts, c)
		}
	}
	if len(contracts) == 0 {
		return nil
	}
	creators, err := store.fakeTokenCreators(ctx, "eth", contracts)
	if err != nil {
		return errors.New("unavailable")
	}
	var creatorList []string
	for _, c := range creators {
		if !slices.Contains(creatorList, c) {
			creatorList = append(creatorList, c)
		}
	}
	if len(creatorList) == 0 {
		return nil
	}
	serial, err := store.fakeTokenDeployerHits(ctx, creatorList)
	if err != nil {
		return errors.New("unavailable")
	}
	for i := range txs {
		if txs[i].TokenTier != tierCounterfeit {
			continue
		}
		if _, ok := serial[creators[tokenOf(txs[i])]]; ok && !slices.Contains(txs[i].Flags, "counterfeit_deployer") {
			txs[i].Flags = append(txs[i].Flags, "counterfeit_deployer")
		}
	}
	return nil
}

// applyLocalHits queries local OFAC / MEW / stablecoin-freeze / scam-lookalike
// / serial-deployer corpora in a single batch via store.riskPoolForAddresses,
// re-tiers ETH fake tokens via scam_fake_tokens, and tags matching rows with
// counterparty_listed, lookalike_known, counterfeit_deployer, and (for real
// outgoing to known poisoners) sent_to_lookalike.
func applyLocalHits(ctx context.Context, store *riskStore, network string, txs []payTx) error {
	if store == nil {
		return errors.New("unavailable")
	}
	if err := applyFakeTokenSet(ctx, store, network, txs); err != nil {
		return err
	}
	if err := applyFakeTokenDeployers(ctx, store, network, txs); err != nil {
		return err
	}
	fam := chains[network].Family
	seen := make(map[string]bool, len(txs))
	var addrs []string
	addAddr := func(raw string) {
		c := canonFlagAddr(raw, fam)
		if c == "" || seen[c] {
			return
		}
		seen[c] = true
		addrs = append(addrs, c)
	}
	for _, tx := range txs {
		addAddr(tx.Counterparty)
		for _, inp := range tx.InputAddresses {
			addAddr(inp)
		}
	}
	if len(addrs) == 0 {
		return nil
	}
	pool := riskPool{}
	for start := 0; start < len(addrs); start += riskPoolQueryChunkSize {
		chunk := addrs[start:min(start+riskPoolQueryChunkSize, len(addrs))]
		part, err := store.riskPoolForAddresses(ctx, network, chunk)
		if err != nil {
			return errors.New("unavailable")
		}
		for k, v := range part {
			pool[k] = v
		}
	}
	for i := range txs {
		candidates := make([]string, 0, 1+len(txs[i].InputAddresses))
		if txs[i].Counterparty != "" {
			candidates = append(candidates, txs[i].Counterparty)
		}
		for _, inp := range txs[i].InputAddresses {
			if inp != "" && !slices.Contains(candidates, inp) {
				candidates = append(candidates, inp)
			}
		}
		var mergedHits []string
		for _, rawCand := range candidates {
			cand := canonFlagAddr(rawCand, fam)
			hits := pool[cand]
			if len(hits) == 0 {
				continue
			}
			for _, h := range hits {
				if !slices.Contains(mergedHits, h) {
					mergedHits = append(mergedHits, h)
				}
			}
			if hasListedCounterpartyHit(hits) {
				if !slices.Contains(txs[i].Flags, "counterparty_listed") {
					txs[i].Flags = append(txs[i].Flags, "counterparty_listed")
				}
				if txs[i].flaggedCounterparty == "" {
					txs[i].flaggedCounterparty = rawCand
				}
			}
			if slices.Contains(hits, "fake_token_deployers") && !slices.Contains(txs[i].Flags, "counterfeit_deployer") {
				txs[i].Flags = append(txs[i].Flags, "counterfeit_deployer")
			}
			if slices.Contains(hits, "scam_lookalikes") {
				if !slices.Contains(txs[i].Flags, "lookalike_known") {
					txs[i].Flags = append(txs[i].Flags, "lookalike_known")
				}
				if txs[i].flaggedLookalike == "" && rawCand != txs[i].Counterparty {
					txs[i].flaggedLookalike = rawCand
				}
				isOfficial := txs[i].TokenTier == tierNative || txs[i].TokenTier == tierBridged
				if txs[i].Direction == "out" && isOfficial && !txs[i].Failed && isPositiveAmount(txs[i].Amount) && rawCand == txs[i].Counterparty && !slices.Contains(txs[i].Flags, "sent_to_lookalike") {
					txs[i].Flags = append(txs[i].Flags, "sent_to_lookalike")
				}
			}
		}
		if len(mergedHits) > 0 {
			txs[i].CounterpartyHits = mergedHits
		}
	}
	return nil
}
