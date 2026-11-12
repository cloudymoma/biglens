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
	// Letterlike BMP double-struck / script exceptions outside U+1D400..U+1D7FF
	'ℂ': 'C', 'ℍ': 'H', 'ℕ': 'N', 'ℙ': 'P', 'ℚ': 'Q', 'ℝ': 'R', 'ℤ': 'Z',
	'ℬ': 'B', 'ℰ': 'E', 'ℱ': 'F', 'ℋ': 'H', 'ℐ': 'I', 'ℒ': 'L', 'ℳ': 'M', 'ℛ': 'R',
	// Superscript / subscript zero
	'⁰': '0', '₀': '0',
}

func foldMathAlnum(r rune) rune {
	if r >= 0x1D400 && r < 0x1D6A4 {
		off := (r - 0x1D400) % 52
		if off < 26 {
			return 'A' + off
		}
		return 'A' + (off - 26)
	}
	if r >= 0x1D7CE && r < 0x1D800 {
		return '0' + (r-0x1D7CE)%10
	}
	return r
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
func normalizeMimicSymbol(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
			continue
		}
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0 // fullwidth ASCII to standard ASCII
		}
		r = foldMathAlnum(r)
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

// lookalike reports whether addresses a and b are distinct addresses that share
// the same first 4 and last 4 characters after the chain prefix (0x for EVM,
// T for TRON, bc1q/bc1p/1/3 stripped for BTC, full string for Solana; spec §5.5, P3.1).
func lookalike(a, b string, fam chainFamily) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	switch fam {
	case familyEVM:
		a = strings.TrimPrefix(strings.ToLower(a), "0x")
		b = strings.TrimPrefix(strings.ToLower(b), "0x")
	case familyTron:
		a = strings.TrimPrefix(a, "T")
		b = strings.TrimPrefix(b, "T")
	case familyBTC:
		al, bl := strings.ToLower(a), strings.ToLower(b)
		switch {
		case strings.HasPrefix(al, "bc1q") && strings.HasPrefix(bl, "bc1q"):
			a, b = al[4:], bl[4:]
		case strings.HasPrefix(al, "bc1p") && strings.HasPrefix(bl, "bc1p"):
			a, b = al[4:], bl[4:]
		case strings.HasPrefix(a, "1") && strings.HasPrefix(b, "1"):
			a, b = a[1:], b[1:]
		case strings.HasPrefix(a, "3") && strings.HasPrefix(b, "3"):
			a, b = a[1:], b[1:]
		default:
			return false
		}
	case familySol:
		// Full base58 address, case-sensitive.
	default:
		return false
	}
	if a == b || len(a) < 8 || len(b) < 8 {
		return false
	}
	return a[:4] == b[:4] && a[len(a)-4:] == b[len(b)-4:]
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

func hasLookalikeInTrust(cp string, trust map[string]trustLevel, fam chainFamily) bool {
	for trustedAddr, lvl := range trust {
		if lvl > trustNone && lookalike(cp, trustedAddr, fam) {
			return true
		}
	}
	return false
}

func hasHighTrustLookalike(cp string, trust map[string]trustLevel, fam chainFamily) bool {
	for trustedAddr, lvl := range trust {
		if lvl == trustHigh && lookalike(cp, trustedAddr, fam) {
			return true
		}
	}
	return false
}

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

	trust := make(map[string]trustLevel)
	tainted := make(map[string]bool)
	knownPoisoners := make(map[string]bool)
	for i := range txs {
		cp := canonFlagAddr(txs[i].Counterparty, fam)
		if cp == "" {
			continue
		}
		if slices.Contains(txs[i].CounterpartyHits, "scam_lookalikes") || slices.Contains(txs[i].Flags, "lookalike_known") {
			tainted[cp] = true
			knownPoisoners[cp] = true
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

		if cp != "" && trust[cp] != trustHigh {
			switch {
			case tx.Direction == "out" && posAttempt:
				if hasLookalikeInTrust(cp, trust, fam) {
					flags = append(flags, "sent_to_lookalike")
					tainted[cp] = true
				}
			default:
				if hasLookalikeInTrust(cp, trust, fam) {
					flags = append(flags, "lookalike")
					tainted[cp] = true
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

		// Update trust set after evaluating flags for this row.
		if isOfficial && !tx.Failed && posVal && !dustVal && cp != "" && !knownPoisoners[cp] {
			switch tx.Direction {
			case "in":
				if !tainted[cp] && trust[cp] < trustLow {
					trust[cp] = trustLow
				}
			case "out":
				if !hasHighTrustLookalike(cp, trust, fam) {
					trust[cp] = trustHigh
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
	for _, tx := range txs {
		cp := canonFlagAddr(tx.Counterparty, fam)
		if cp == "" || seen[cp] {
			continue
		}
		seen[cp] = true
		addrs = append(addrs, cp)
	}
	if len(addrs) == 0 {
		return nil
	}
	pool, err := store.riskPoolForAddresses(ctx, network, addrs)
	if err != nil {
		return errors.New("unavailable")
	}
	for i := range txs {
		cp := canonFlagAddr(txs[i].Counterparty, fam)
		hits := pool[cp]
		if len(hits) == 0 {
			continue
		}
		txs[i].CounterpartyHits = slices.Clone(hits)
		if hasListedCounterpartyHit(hits) && !slices.Contains(txs[i].Flags, "counterparty_listed") {
			txs[i].Flags = append(txs[i].Flags, "counterparty_listed")
		}
		if slices.Contains(hits, "fake_token_deployers") && !slices.Contains(txs[i].Flags, "counterfeit_deployer") {
			txs[i].Flags = append(txs[i].Flags, "counterfeit_deployer")
		}
		if slices.Contains(hits, "scam_lookalikes") {
			if !slices.Contains(txs[i].Flags, "lookalike_known") {
				txs[i].Flags = append(txs[i].Flags, "lookalike_known")
			}
			isOfficial := txs[i].TokenTier == tierNative || txs[i].TokenTier == tierBridged
			if txs[i].Direction == "out" && isOfficial && !txs[i].Failed && isPositiveAmount(txs[i].Amount) && !slices.Contains(txs[i].Flags, "sent_to_lookalike") {
				txs[i].Flags = append(txs[i].Flags, "sent_to_lookalike")
			}
		}
	}
	return nil
}
