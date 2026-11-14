package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

const (
	payHeadsCacheTTL              = 4 * time.Second
	payRecentCacheTTL             = 4 * time.Second
	payHistoryRetainTTL           = 15 * time.Minute
	payHistoryMinStaleRetryWindow = 15 * time.Second
	payLiveTotalTimeout           = 15 * time.Second
	payAlertWindow                = 24 * time.Hour
)

var (
	payHistoryCacheTTL     = 60 * time.Second
	payHistoryBgRefreshTTL = 5 * time.Minute
)

var payLagSamplers = map[string]*lagSampler{
	"eth":  {},
	"arb":  {},
	"op":   {},
	"base": {},
	"tron": {},
	"btc":  {},
	"sol":  {},
}

type payLiveResponse struct {
	Asset           string          `json:"asset"`
	Network         string          `json:"network"`
	NetworkLabel    string          `json:"network_label"`
	Address         string          `json:"address"`
	ChecksumWarning bool            `json:"checksum_warning,omitempty"`
	AsOf            string          `json:"as_of"`
	Heads           payHeads        `json:"heads"`
	Balance         []payBalanceRow `json:"balance"`
	BalanceError    string          `json:"balance_error,omitempty"`
	Latest          *payTx          `json:"latest"`
	HistoryWarm     bool            `json:"history_warm"`
	Alerts          []payAlert      `json:"alerts"`
	Sources         []riskSource    `json:"sources"`
}

type payHistoryResponse struct {
	Asset           string          `json:"asset"`
	Network         string          `json:"network"`
	Address         string          `json:"address"`
	ChecksumWarning bool            `json:"checksum_warning,omitempty"`
	AsOf            string          `json:"as_of"`
	Since           string          `json:"since"`
	Txs             []payTx         `json:"txs"`
	Scope           payHistoryScope `json:"scope"`
	Sources         []riskSource    `json:"sources"`
}

type payAlert struct {
	Severity string `json:"severity"` // critical | warning
	Code     string `json:"code"`     // own_address_frozen | own_address_sanctioned | own_address_poisoner | own_address_flagged | own_address_eip7702 | own_address_ata_owner | own_address_ata_delegate | own_address_tron_permission | counterfeit_received | sent_to_lookalike | counterparty_listed | poisoning_received
	Message  string `json:"message"`
	TxHash   string `json:"tx_hash,omitempty"`
	Address  string `json:"address,omitempty"` // related address or contract (e.g. EIP-7702 delegate, ATA owner/delegate, TRON signer, listed counterparty)
}

type cachedPayHistory struct {
	txs           []payTx
	scope         payHistoryScope
	since         string
	freshUntil    time.Time
	bgFreshUntil  time.Time
	retryAfter    time.Time
	retainedUntil time.Time
	invalidated   bool
}

func (e *cachedPayHistory) remainingRetainTTL(now time.Time, fallback time.Duration) (time.Duration, bool) {
	if e == nil || e.retainedUntil.IsZero() {
		return fallback, true
	}
	rem := e.retainedUntil.Sub(now)
	if rem <= 0 {
		return 0, false
	}
	return rem, true
}

func (e *cachedPayHistory) isStaleForHistory(now time.Time) bool {
	return e != nil && (e.invalidated || (!e.freshUntil.IsZero() && !now.Before(e.freshUntil)))
}

func (e *cachedPayHistory) isStaleForLiveBg(now time.Time) bool {
	return e != nil && !e.bgFreshUntil.IsZero() && !now.Before(e.bgFreshUntil)
}

func runSafePayBgRefresh(wg *sync.WaitGroup, network, asset string, fn func()) {
	if wg != nil {
		wg.Add(1)
	}
	go func() {
		if wg != nil {
			defer wg.Done()
		}
		defer func() {
			if r := recover(); r != nil {
				slog.Error("payment check background history refresh panic", "network", network, "asset", asset, "panic", r)
			}
		}()
		fn()
	}()
}

// rpcsFor returns the configured RPC endpoint list for network from l2Chains
// (populated at startup by applyCryptoGasConfig; spec Task 10).
func rpcsFor(network string) []string {
	for i := range l2Chains {
		if l2Chains[i].ID == network {
			return l2Chains[i].RPCs
		}
	}
	return nil
}

func (h *APIHandler) payRPCs(network string) []string {
	if h != nil && h.risk != nil && len(h.risk.chainRPCs[network]) > 0 {
		return h.risk.chainRPCs[network]
	}
	return rpcsFor(network)
}

func (h *APIHandler) payBlockscoutURL(network string) string {
	if h != nil && h.risk != nil {
		return h.risk.blockscoutURL(network)
	}
	return (PaymentCheckConfig{}).blockscoutURL(network)
}

func (h *APIHandler) payRiskStore() *riskStore {
	if h != nil && h.risk != nil {
		return h.risk.store
	}
	return nil
}

func clonePayTxs(src []payTx) []payTx {
	if len(src) == 0 {
		return []payTx{}
	}
	out := make([]payTx, len(src))
	for i := range src {
		out[i] = src[i]
		out[i].Flags = slices.Clone(src[i].Flags)
		if out[i].Flags == nil {
			out[i].Flags = []string{}
		}
		out[i].CounterpartyHits = slices.Clone(src[i].CounterpartyHits)
		out[i].InputAddresses = slices.Clone(src[i].InputAddresses)
	}
	return out
}

func (h *APIHandler) fetchAndSampleHeads(ctx context.Context, network string) (payHeads, error) {
	var (
		heads payHeads
		err   error
	)
	switch network {
	case "btc":
		heads, err = fetchBTCHeads(ctx)
	case "sol":
		heads, err = fetchSolanaHeads(ctx, h.payRPCs("sol"))
	case "tron":
		heads, err = fetchTronHeads(ctx)
	default:
		heads, err = fetchEVMHeads(ctx, h.payRPCs(network))
	}
	if err != nil {
		return payHeads{}, err
	}
	if sampler := payLagSamplers[network]; sampler != nil {
		heads.SafeLagSec, heads.FinalLagSec = sampler.observe(time.Now(), heads.SafeLagSec, heads.FinalLagSec)
	}
	if h.cache != nil {
		h.cache.SetWithTTL("pay:heads:"+network, heads, payHeadsCacheTTL)
	}
	return heads, nil
}

func (h *APIHandler) getPayHeads(ctx context.Context, network string) (payHeads, error) {
	key := "pay:heads:" + network
	if h.cache != nil {
		if cached, ok := h.cache.Get(key); ok {
			return cached.(payHeads), nil
		}
		v, err, _ := h.sf.Do(key, func() (any, error) {
			if cached, ok := h.cache.Get(key); ok {
				return cached, nil
			}
			return h.fetchAndSampleHeads(ctx, network)
		})
		if err != nil {
			return payHeads{}, err
		}
		return v.(payHeads), nil
	}
	return h.fetchAndSampleHeads(ctx, network)
}

func (h *APIHandler) getPayRecent(ctx context.Context, blockscoutURL, asset, network, addr string, heads payHeads) ([]payTx, error) {
	key := "pay:recent:" + network + ":" + asset + ":" + addr
	if h.cache != nil {
		if cached, ok := h.cache.Get(key); ok {
			return clonePayTxs(cached.([]payTx)), nil
		}
	}
	v, err, _ := h.sf.Do(key, func() (any, error) {
		if h.cache != nil {
			if cached, ok := h.cache.Get(key); ok {
				return cached, nil
			}
		}
		var (
			txs []payTx
			err error
		)
		switch network {
		case "btc":
			txs, err = fetchBTCRecent(ctx, addr)
		case "sol":
			txs, err = fetchSolanaRecent(ctx, h.cache, h.payRPCs("sol"), asset, addr, heads)
		case "tron":
			txs, err = fetchTronRecent(ctx, asset, addr)
		default:
			txs, err = fetchEVMRecent(ctx, blockscoutURL, asset, network, addr)
		}
		if err != nil {
			return txs, err
		}
		if h.cache != nil && len(txs) > 0 {
			h.cache.SetWithTTL(key, clonePayTxs(txs), payRecentCacheTTL)
		}
		return txs, nil
	})
	if err != nil {
		if v != nil {
			if partial, ok := v.([]payTx); ok && len(partial) > 0 {
				return clonePayTxs(partial), err
			}
		}
		return nil, err
	}
	return clonePayTxs(v.([]payTx)), nil
}

func classifyPayTxs(txs []payTx, network string, heads payHeads, nowUnix int64) {
	for i := range txs {
		var blockTime int64
		if txs[i].Timestamp != "" {
			if t, err := time.Parse(time.RFC3339, txs[i].Timestamp); err == nil {
				blockTime = t.Unix()
			}
		}
		switch network {
		case "btc":
			txs[i].Level, txs[i].Progress, txs[i].EstSecLeft = classifyBTC(txs[i].Block, heads)
		case "sol":
			txs[i].Level, txs[i].Progress, txs[i].EstSecLeft = classifySolana(txs[i].Block, blockTime, txs[i].Failed, heads, nowUnix)
		case "tron":
			txs[i].Level, txs[i].Progress, txs[i].EstSecLeft = classifyTron(txs[i].Block, blockTime, txs[i].Failed, heads)
		default:
			txs[i].Level, txs[i].Progress, txs[i].EstSecLeft = classifyEVM(txs[i].Block, blockTime, txs[i].Failed, heads, nowUnix)
		}
	}
}

func hasAssetFreezeSupport(asset, network string) bool {
	for _, tok := range tokensFor(asset, network) {
		if tok.FreezeSel != "" {
			return true
		}
	}
	return false
}

func isWithinAlertWindow(ts string, now time.Time) bool {
	if ts == "" {
		// Unsettled RPC log in (finalized-50, latest] or 0-conf BTC mempool tx without timestamp is fresh.
		return true
	}
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return false
	}
	return now.Sub(t) <= payAlertWindow
}

func effectiveHistoryCutoff(entry *cachedPayHistory) (string, bool) {
	if entry == nil {
		return "", false
	}
	if entry.scope.Truncated && len(entry.txs) > 0 {
		var oldest time.Time
		for i := range entry.txs {
			t, err := time.Parse(time.RFC3339, entry.txs[i].Timestamp)
			if err != nil {
				continue
			}
			if oldest.IsZero() || t.Before(oldest) {
				oldest = t
			}
		}
		if !oldest.IsZero() {
			return oldest.UTC().Format(time.RFC3339), true
		}
	}
	return entry.since, false
}

func isTxExpectedInHistory(tx payTx, histCutoff string, truncatedStrict bool, now time.Time) bool {
	if tx.TxHash == "" {
		return false
	}
	if tx.Timestamp == "" {
		return true
	}
	txTime, err := time.Parse(time.RFC3339, tx.Timestamp)
	if err != nil {
		return false
	}
	if histCutoff != "" {
		if cutoffTime, err := time.Parse(time.RFC3339, histCutoff); err == nil {
			if truncatedStrict {
				return txTime.After(cutoffTime)
			}
			return !txTime.Before(cutoffTime)
		}
	}
	return now.Sub(txTime) <= payHistoryWindow
}

func formatListedSources(hits []string) string {
	var labels []string
	for _, h := range hits {
		var l string
		switch h {
		case "ofac":
			l = "OFAC SDN"
		case "mew_darklist":
			l = "MEW darklist"
		case "stablecoin", "tron_stablecoin":
			l = "stablecoin freeze list"
		case "scam_lookalikes":
			l = "Scam Radar poisoner"
		case "fake_token_deployers":
			l = "Scam Radar fake-token deployer"
		}
		if l != "" && !slices.Contains(labels, l) {
			labels = append(labels, l)
		}
	}
	if len(labels) == 0 {
		return "local risk list"
	}
	return strings.Join(labels, ", ")
}

func (h *APIHandler) ownTronPermissions(ctx context.Context, addr string) (tronAccountPerms, string) {
	key := "pay:tronperm:" + addr
	if h.cache != nil {
		if v, ok := h.cache.Get(key); ok {
			return v.(tronAccountPerms), ""
		}
	}
	_, perms, code := fetchTronAccountOnce(ctx, "/wallet/getaccount", addr)
	if code != "" {
		return tronAccountPerms{}, code
	}
	if h.cache != nil {
		h.cache.SetWithTTL(key, perms, payOwnCodeTTL)
	}
	return perms, ""
}

func tronForeignPermAddrs(addr string, perms tronAccountPerms) []string {
	var out []string
	addPerm := func(p *tronPermission) {
		if p == nil {
			return
		}
		for _, k := range p.Keys {
			if k.Weight <= 0 {
				continue
			}
			norm := normalizeTronPermKeyAddr(k.Address)
			if norm != "" && norm != addr && !slices.Contains(out, norm) {
				out = append(out, norm)
			}
		}
	}
	addPerm(perms.Owner)
	for i := range perms.Active {
		addPerm(&perms.Active[i])
	}
	return out
}

func payTronPermissionAlert(asset, addr string, perms tronAccountPerms, foreignHits riskPool) *payAlert {
	evalOne := func(label string, p *tronPermission, isOwner bool) *payAlert {
		if p == nil || len(p.Keys) == 0 {
			return nil
		}
		threshold := p.Threshold
		if threshold <= 0 {
			threshold = 1
		}
		var (
			selfWeight      int64
			foreignWeight   int64
			foreignAddrs    []string
			soloForeignAddr string
		)
		foreignWeights := make(map[string]int64)
		for _, k := range p.Keys {
			if k.Weight <= 0 {
				continue
			}
			norm := normalizeTronPermKeyAddr(k.Address)
			if norm == "" {
				continue
			}
			if norm == addr {
				selfWeight += k.Weight
			} else {
				foreignWeight += k.Weight
				foreignWeights[norm] += k.Weight
				if !slices.Contains(foreignAddrs, norm) {
					foreignAddrs = append(foreignAddrs, norm)
				}
				if soloForeignAddr == "" && foreignWeights[norm] >= threshold {
					soloForeignAddr = norm
				}
			}
		}
		firstForeign := ""
		if len(foreignAddrs) > 0 {
			firstForeign = foreignAddrs[0]
		}
		for _, fa := range foreignAddrs {
			if hits := foreignHits[fa]; len(hits) > 0 {
				return &payAlert{
					Severity: "critical",
					Code:     "own_address_tron_permission",
					Message:  fmt.Sprintf("TRON %s grants signing weight to flagged address %s (%s) — revoke unauthorized keys immediately.", label, fa, formatListedSources(hits)),
					Address:  fa,
				}
			}
		}
		canMoveOrReassign := isOwner || tronActiveOpsCanMoveFundsOrPerms(p.Operations)
		if selfWeight < threshold {
			if !canMoveOrReassign {
				target := firstForeign
				if target == "" {
					target = "another key"
				}
				return &payAlert{
					Severity: "warning",
					Code:     "own_address_tron_permission",
					Message:  fmt.Sprintf("TRON %s delegates non-transfer operations (e.g. staking/resource delegation) to %s — it cannot transfer %s or update permissions.", label, target, asset),
					Address:  firstForeign,
				}
			}
			var msg string
			switch {
			case selfWeight == 0 && firstForeign != "":
				msg = fmt.Sprintf("TRON %s has been reassigned to %s (threshold %d, your weight 0) — this key cannot sign alone and incoming %s may be controlled by another address.", label, firstForeign, threshold, asset)
			case firstForeign != "":
				msg = fmt.Sprintf("TRON %s requires threshold %d while this address holds weight %d alongside %s — this key cannot move %s alone.", label, threshold, selfWeight, firstForeign, asset)
			default:
				msg = fmt.Sprintf("TRON %s requires threshold %d while this address holds weight %d — this key cannot move %s alone.", label, threshold, selfWeight, asset)
			}
			return &payAlert{
				Severity: "critical",
				Code:     "own_address_tron_permission",
				Message:  msg,
				Address:  firstForeign,
			}
		}
		if len(foreignAddrs) > 0 {
			if canMoveOrReassign && foreignWeight >= threshold {
				if soloForeignAddr != "" {
					return &payAlert{
						Severity: "critical",
						Code:     "own_address_tron_permission",
						Message:  fmt.Sprintf("TRON %s allows %s (weight %d, threshold %d) to move %s or update permissions unilaterally without your signature.", label, soloForeignAddr, foreignWeights[soloForeignAddr], threshold, asset),
						Address:  soloForeignAddr,
					}
				}
				return &payAlert{
					Severity: "critical",
					Code:     "own_address_tron_permission",
					Message:  fmt.Sprintf("TRON %s allows foreign keys (%s; combined weight %d, threshold %d) to move %s or update permissions without your signature.", label, firstForeign, foreignWeight, threshold, asset),
					Address:  firstForeign,
				}
			}
			if !canMoveOrReassign {
				return &payAlert{
					Severity: "warning",
					Code:     "own_address_tron_permission",
					Message:  fmt.Sprintf("TRON %s delegates non-transfer operations (e.g. staking/resource delegation) to %s — it cannot transfer %s or update permissions.", label, firstForeign, asset),
					Address:  firstForeign,
				}
			}
			msg := fmt.Sprintf("TRON %s includes co-signer %s (weight %d of threshold %d; your weight %d) — that key cannot meet the threshold alone, but verify it is authorized.", label, firstForeign, foreignWeights[firstForeign], threshold, selfWeight)
			if len(foreignAddrs) > 1 {
				msg = fmt.Sprintf("TRON %s includes %d co-signers (%s; combined weight %d of threshold %d; your weight %d) — those keys cannot meet the threshold without your signature, but verify all are authorized.", label, len(foreignAddrs), firstForeign, foreignWeight, threshold, selfWeight)
			}
			return &payAlert{
				Severity: "warning",
				Code:     "own_address_tron_permission",
				Message:  msg,
				Address:  firstForeign,
			}
		}
		return nil
	}

	var warnCand *payAlert
	if a := evalOne("owner permission", perms.Owner, true); a != nil {
		if a.Severity == "critical" {
			return a
		}
		warnCand = a
	}
	for i := range perms.Active {
		lbl := "active permission"
		if name := displayContractName(perms.Active[i].PermissionName); name != "" && name != "active" {
			lbl = fmt.Sprintf("active permission %q", name)
		}
		if a := evalOne(lbl, &perms.Active[i], false); a != nil {
			if a.Severity == "critical" {
				return a
			}
			if warnCand == nil {
				warnCand = a
			}
		}
	}
	return warnCand
}

func paySolanaATAAlerts(asset, addr string, auths []solanaATAAuth, delegateHits riskPool) []payAlert {
	var out []payAlert
	for _, auth := range auths {
		if !auth.Initialized {
			continue
		}
		acctKind := "Canonical"
		if auth.IsNonCanonical {
			acctKind = "Non-canonical"
		}
		if auth.Owner != "" && auth.Owner != addr {
			out = append(out, payAlert{
				Severity: "critical",
				Code:     "own_address_ata_owner",
				Message:  fmt.Sprintf("%s %s token account (%s) is owned by %s instead of this wallet — incoming %s will be controlled by that address.", acctKind, auth.Token, auth.ATA, auth.Owner, asset),
				Address:  auth.Owner,
			})
		}
		if auth.Delegate != "" && auth.Delegate != addr {
			if auth.HasDelegatedAmt && auth.DelegatedAmount != nil && auth.DelegatedAmount.Sign() <= 0 {
				continue
			}
			allowance := "an approved amount"
			if auth.DelegatedAmount != nil {
				allowance = formatUnits(auth.DelegatedAmount, auth.Decimals) + " " + auth.Token
			}
			if hits := delegateHits[auth.Delegate]; len(hits) > 0 {
				out = append(out, payAlert{
					Severity: "critical",
					Code:     "own_address_ata_delegate",
					Message:  fmt.Sprintf("%s %s token account (%s) has an active delegate approval (%s) to flagged address %s (%s) — incoming %s can be swept.", acctKind, auth.Token, auth.ATA, allowance, auth.Delegate, formatListedSources(hits), asset),
					Address:  auth.Delegate,
				})
			} else {
				out = append(out, payAlert{
					Severity: "warning",
					Code:     "own_address_ata_delegate",
					Message:  fmt.Sprintf("%s %s token account (%s) has an active delegate approval (%s) to %s — that address can transfer up to the approved amount.", acctKind, auth.Token, auth.ATA, allowance, auth.Delegate),
					Address:  auth.Delegate,
				})
			}
		}
	}
	return out
}

func parsePaymentCheckParams(w http.ResponseWriter, r *http.Request) (asset, network, addr string, checksumWarn, ok bool) {
	if r.Method != http.MethodGet {
		writeError(w, "method not allowed", http.StatusMethodNotAllowed)
		return "", "", "", false, false
	}
	asset = strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("asset")))
	network = strings.ToLower(strings.TrimSpace(r.URL.Query().Get("network")))
	if !validPair(asset, network) {
		writeError(w, "unsupported asset/network", http.StatusBadRequest)
		return "", "", "", false, false
	}
	parsedAddr, warn, err := parseChainAddress(network, r.URL.Query().Get("address"))
	if err != nil {
		writeError(w, err.Error(), http.StatusBadRequest)
		return "", "", "", false, false
	}
	return asset, network, parsedAddr, warn, true
}

func (h *APIHandler) PaymentCheckLive(w http.ResponseWriter, r *http.Request) {
	asset, network, addr, checksumWarn, ok := parsePaymentCheckParams(w, r)
	if !ok {
		return
	}

	bgCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), payLiveTotalTimeout)
	defer cancel()

	now := time.Now().UTC()
	rpcs := h.payRPCs(network)
	bsURL := h.payBlockscoutURL(network)
	store := h.payRiskStore()

	heads, headsErr := h.getPayHeads(bgCtx, network)

	var (
		balanceRows       []payBalanceRow
		unsettledTxs      []payTx
		unsettledErr      error
		recentTxs         []payTx
		recentErr         error
		histTxs           []payTx
		histEntry         *cachedPayHistory
		histCutoff        string
		histTruncated     bool
		hasHistCache      bool
		histBgStale       bool
		freezeStates      []issuerFreezeState
		freezeErrCode     string
		ownHits           []string
		ownFreezeStates   []stablecoinState
		ownCode           evmCodeInfo
		ownCodeErr        string
		solATAAuths       []solanaATAAuth
		solAuxBalanceRows []payBalanceRow
		solAuxATAAuths    []solanaATAAuth
		tronPerms         tronAccountPerms
		tronPermErr       string
		localErr          error
	)

	checkFreeze := hasAssetFreezeSupport(asset, network)
	g, ctx := errgroup.WithContext(bgCtx)

	// 1. Balance (bounded by payUpstreamTimeout so 9 calls at concurrency 4 cannot drag /live)
	g.Go(func() error {
		balCtx, balCancel := context.WithTimeout(ctx, payUpstreamTimeout)
		defer balCancel()
		switch network {
		case "btc":
			balanceRows = fetchBTCBalances(balCtx, addr, heads)
		case "sol":
			balanceRows, solATAAuths = fetchSolanaBalancesAndAuth(balCtx, rpcs, asset, addr)
		case "tron":
			if asset == "TRX" {
				balanceRows, tronPerms, tronPermErr = fetchTronBalancesAndPerms(balCtx, asset, addr)
				if tronPermErr == "" && h.cache != nil {
					h.cache.SetWithTTL("pay:tronperm:"+addr, tronPerms, payOwnCodeTTL)
				}
			} else {
				balanceRows = fetchTronBalances(balCtx, asset, addr)
			}
		default:
			balanceRows = fetchEVMBalances(balCtx, rpcs, asset, network, addr)
		}
		return nil
	})

	// 2. Unsettled logs (EVM stablecoins) OR lightweight recent txs (BTC, Solana, TRON, EVM native ETH)
	g.Go(func() error {
		switch {
		case network == "btc" || network == "sol" || network == "tron":
			recentTxs, recentErr = h.getPayRecent(ctx, "", asset, network, addr, heads)
		case asset == "ETH":
			recentTxs, recentErr = h.getPayRecent(ctx, bsURL, asset, network, addr, heads)
		default:
			if heads.Latest > 0 {
				fromBlock := uint64(1)
				if heads.Finalized > 50 {
					fromBlock = heads.Finalized - 50
				}
				unsettledTxs, unsettledErr = fetchEVMUnsettled(ctx, rpcs, asset, network, addr, fromBlock, heads.Latest)
			}
		}
		return nil
	})

	histKey := "pay:hist:" + network + ":" + asset + ":" + addr

	// 3. Non-blocking read of 7-day history cache (never fetches history synchronously)
	g.Go(func() error {
		if h.cache != nil {
			if cached, ok := h.cache.Get(histKey); ok {
				if entry, ok := cached.(*cachedPayHistory); ok {
					histEntry = entry
					histTxs = clonePayTxs(entry.txs)
					histCutoff, histTruncated = effectiveHistoryCutoff(entry)
					hasHistCache = true
					histBgStale = entry.isStaleForLiveBg(now)
				}
			}
		}
		return nil
	})

	// 4. Own address issuer freeze check (on Solana, also reuses getTokenAccountsByOwner for non-canonical token accounts)
	if checkFreeze {
		g.Go(func() error {
			if network == "sol" {
				freezeStates, solAuxBalanceRows, solAuxATAAuths, freezeErrCode = checkSolanaFreezeAndAuxAccounts(ctx, rpcs, addr, asset)
				return nil
			}
			freezeStates, freezeErrCode = checkIssuerFreeze(ctx, network, addr, asset, rpcs)
			return nil
		})
	}

	// 4b. Own address EIP-7702 delegation (EVM; same RPCs as the freeze check)
	if eip7702Chains[network] {
		g.Go(func() error {
			ownCode, ownCodeErr = h.ownAddressCode(ctx, network, addr, rpcs)
			return nil
		})
	}

	// 4c. Own address TRON account permissions (for non-TRX assets on TRON; TRX shares /wallet/getaccount with balance)
	if network == "tron" && asset != "TRX" {
		g.Go(func() error {
			pCtx, pCancel := context.WithTimeout(ctx, payUpstreamTimeout)
			defer pCancel()
			tronPerms, tronPermErr = h.ownTronPermissions(pCtx, addr)
			return nil
		})
	}

	// 5. Own address local screening (OFAC, MEW darklist, Scam Radar poisoners & deployers, local freeze history)
	g.Go(func() error {
		if store == nil {
			localErr = fmt.Errorf("unavailable")
			return nil
		}
		pool, err := store.riskPoolForAddresses(ctx, network, []string{addr})
		if err != nil {
			localErr = fmt.Errorf("unavailable")
			return nil
		}
		ownHits = slices.Clone(pool[addr])
		if slices.Contains(ownHits, "stablecoin") {
			st, err := store.stablecoinStates(ctx, addr)
			if err != nil {
				localErr = fmt.Errorf("unavailable")
				return nil
			}
			ownFreezeStates = st
		} else if slices.Contains(ownHits, "tron_stablecoin") {
			st, err := store.tronStablecoinStates(ctx, addr)
			if err != nil {
				localErr = fmt.Errorf("unavailable")
				return nil
			}
			ownFreezeStates = st
		}
		return nil
	})

	_ = g.Wait()

	if len(solAuxBalanceRows) > 0 {
		balanceRows = append(balanceRows, solAuxBalanceRows...)
	}
	if len(solAuxATAAuths) > 0 {
		solATAAuths = append(solATAAuths, solAuxATAAuths...)
	}

	var (
		delegateBS        blockscoutAddressInfo
		delegateBSCode    string
		delegateLocalHits []string
		delegateLocalErr  error
	)
	if ownCode.Kind == evmCodeDelegated && ownCode.Delegate != "" {
		var dg sync.WaitGroup
		dg.Add(2)
		go func() {
			defer dg.Done()
			delegateBS, delegateBSCode = h.ownDelegateBlockscout(bgCtx, network, bsURL, ownCode.Delegate)
		}()
		go func() {
			defer dg.Done()
			if store == nil {
				delegateLocalErr = fmt.Errorf("unavailable")
				return
			}
			pool, err := store.riskPoolForAddresses(bgCtx, network, []string{ownCode.Delegate})
			if err != nil {
				delegateLocalErr = fmt.Errorf("unavailable")
				return
			}
			delegateLocalHits = slices.Clone(pool[ownCode.Delegate])
		}()
		dg.Wait()
		if delegateLocalErr != nil {
			localErr = fmt.Errorf("unavailable")
		}
	}

	staleHist := false
	var missingExpectedHashes []string
	if hasHistCache && h.cache != nil && (len(unsettledTxs) > 0 || len(recentTxs) > 0) {
		histHashes := make(map[string]struct{}, len(histTxs))
		for i := range histTxs {
			histHashes[strings.ToLower(histTxs[i].TxHash)] = struct{}{}
		}
		seenMissing := make(map[string]bool)
		for _, list := range [][]payTx{unsettledTxs, recentTxs} {
			for i := range list {
				if isTxExpectedInHistory(list[i], histCutoff, histTruncated, now) {
					lh := strings.ToLower(list[i].TxHash)
					if _, exists := histHashes[lh]; !exists {
						staleHist = true
						if !seenMissing[lh] {
							seenMissing[lh] = true
							missingExpectedHashes = append(missingExpectedHashes, lh)
						}
					}
				}
			}
		}
	}
	if hasHistCache && h.cache != nil && (staleHist || histBgStale) {
		freshTTL := payHistoryCacheTTL
		bgTTL := payHistoryBgRefreshTTL
		retainTTL := max(bgTTL, payHistoryRetainTTL)
		shouldSpawnBg := histBgStale
		if staleHist && histEntry != nil {
			canRetryInvalidated := !histEntry.invalidated || histEntry.retryAfter.IsZero() || !now.Before(histEntry.retryAfter)
			if !histEntry.invalidated {
				// Retain existing history rows so 24h alerts never vanish while the
				// history indexer catches up, while marking the entry invalidated so
				// explicit /history calls refetch immediately.
				if remTTL, ok := histEntry.remainingRetainTTL(now, retainTTL); ok {
					invCopy := *histEntry
					invCopy.invalidated = true
					invCopy.retryAfter = now.Add(min(freshTTL, payHistoryMinStaleRetryWindow))
					h.cache.SetWithTTL(histKey, &invCopy, remTTL)
				} else {
					h.cache.Delete(histKey)
				}
			}
			if canRetryInvalidated {
				shouldSpawnBg = true
			}
		}
		if shouldSpawnBg {
			var solHeads payHeads
			if network == "sol" {
				solHeads = heads
			}
			expected := slices.Clone(missingExpectedHashes)
			runSafePayBgRefresh(&h.payBgWG, network, asset, func() {
				rCtx, rCancel := context.WithTimeout(context.Background(), payTronHistoryTimeout)
				defer rCancel()
				_, _ = h.loadAndCachePayHistory(rCtx, histKey, asset, network, addr, bsURL, rpcs, solHeads, time.Now().UTC(), freshTTL, bgTTL, expected)
			})
		}
	}

	candidates := mergeTxs(unsettledTxs, recentTxs, histTxs)
	classifyPayTxs(candidates, network, heads, now.Unix())
	if len(candidates) > 0 {
		if err := applyLocalHits(bgCtx, store, network, candidates); err != nil {
			localErr = fmt.Errorf("unavailable")
		}
	}
	applyFlags(candidates, asset, chains[network].Family)

	var latest *payTx
	for i := range candidates {
		tx := &candidates[i]
		if tx.Direction != "in" || tx.Failed {
			continue
		}
		if tx.TokenTier != tierNative && tx.TokenTier != tierBridged {
			continue
		}
		if slices.Contains(tx.Flags, "zero_value") || slices.Contains(tx.Flags, "dust") {
			continue
		}
		cpTx := *tx
		latest = &cpTx
		break
	}

	alerts := []payAlert{}
	liveFrozenTokens := make(map[string]bool, len(freezeStates))
	liveCheckedTokens := make(map[string]bool, len(freezeStates))
	for _, st := range freezeStates {
		liveCheckedTokens[st.Token] = true
		if st.Frozen {
			liveFrozenTokens[st.Token] = true
			alerts = append(alerts, payAlert{
				Severity: "critical",
				Code:     "own_address_frozen",
				Message:  fmt.Sprintf("This address is frozen by the %s contract — received %s cannot be moved.", st.Token, asset),
			})
		}
	}
	for _, st := range ownFreezeStates {
		if st.Action == "unfreeze" || liveFrozenTokens[st.Token] {
			continue
		}
		// If live contract freeze check succeeded for this exact token and found it unfrozen,
		// the address was unfrozen on-chain after the daily BigQuery sync cursor.
		if checkFreeze && freezeErrCode == "" && (liveCheckedTokens[st.Token] || st.Token == asset) {
			continue
		}
		if st.Token == asset {
			alerts = append(alerts, payAlert{
				Severity: "critical",
				Code:     "own_address_frozen",
				Message:  fmt.Sprintf("Local freeze history records this address as frozen by the %s contract (live contract check unavailable) — received %s may be unmovable.", st.Token, asset),
			})
		} else {
			alerts = append(alerts, payAlert{
				Severity: "warning",
				Code:     "own_address_frozen",
				Message:  fmt.Sprintf("This address is frozen by the %s contract in local freeze history — stablecoins on this address may be blocked.", st.Token),
			})
		}
	}
	if slices.Contains(ownHits, "ofac") {
		alerts = append(alerts, payAlert{
			Severity: "critical",
			Code:     "own_address_sanctioned",
			Message:  "This address appears on the OFAC SDN sanctions list.",
		})
	}
	if slices.Contains(ownHits, "scam_lookalikes") {
		alerts = append(alerts, payAlert{
			Severity: "critical",
			Code:     "own_address_poisoner",
			Message:  "This address is a known address-poisoning sender in Scam Radar — verify character-by-character that you entered your own receiving address.",
		})
	}
	if slices.Contains(ownHits, "mew_darklist") {
		alerts = append(alerts, payAlert{
			Severity: "warning",
			Code:     "own_address_flagged",
			Message:  "This address appears on the MyEtherWallet phishing/scam darklist — verify you entered your own receiving address.",
		})
	}
	if slices.Contains(ownHits, "fake_token_deployers") {
		alerts = append(alerts, payAlert{
			Severity: "warning",
			Code:     "own_address_flagged",
			Message:  "This address is recorded in Scam Radar as a serial counterfeit-token deployer on Ethereum — verify you entered your own receiving address.",
		})
	}
	if ownCode.Kind == evmCodeDelegated {
		screenIncomplete := delegateBSCode != "" || delegateLocalErr != nil
		alerts = append(alerts, payEIP7702Alert(ownCode.Delegate, delegateBS, delegateBSCode, delegateLocalHits, screenIncomplete))
	}
	if network == "sol" && len(solATAAuths) > 0 {
		var solDelAddrs []string
		for _, auth := range solATAAuths {
			if auth.Delegate != "" && auth.Delegate != addr && !slices.Contains(solDelAddrs, auth.Delegate) {
				solDelAddrs = append(solDelAddrs, auth.Delegate)
			}
		}
		var solDelHits riskPool
		if store != nil && len(solDelAddrs) > 0 {
			var err error
			solDelHits, err = store.riskPoolForAddresses(bgCtx, "sol", solDelAddrs)
			if err != nil {
				localErr = fmt.Errorf("unavailable")
			}
		}
		alerts = append(alerts, paySolanaATAAlerts(asset, addr, solATAAuths, solDelHits)...)
	}
	if network == "tron" && tronPermErr == "" {
		var tronForeignHits riskPool
		if store != nil {
			if foreignAddrs := tronForeignPermAddrs(addr, tronPerms); len(foreignAddrs) > 0 {
				var err error
				tronForeignHits, err = store.riskPoolForAddresses(bgCtx, "tron", foreignAddrs)
				if err != nil {
					localErr = fmt.Errorf("unavailable")
				}
			}
		}
		if a := payTronPermissionAlert(asset, addr, tronPerms, tronForeignHits); a != nil {
			alerts = append(alerts, *a)
		}
	}
	type txAlertCand struct {
		prio  int
		alert payAlert
	}
	var txAlertOrder []string
	txAlerts := make(map[string]txAlertCand)
	for _, tx := range candidates {
		if !isWithinAlertWindow(tx.Timestamp, now) {
			continue
		}
		sym := sanitizeTokenSymbol(tx.Symbol)
		if sym == "" {
			sym = asset
		}
		var cand txAlertCand
		switch {
		case slices.Contains(tx.Flags, "counterfeit_token"):
			cand = txAlertCand{
				prio: 4,
				alert: payAlert{
					Severity: "critical",
					Code:     "counterfeit_received",
					Message:  fmt.Sprintf("Counterfeit %s transfer (%s %s) detected in the last 24h — not genuine %s.", asset, tx.Amount, sym, asset),
					TxHash:   tx.TxHash,
				},
			}
		case slices.Contains(tx.Flags, "sent_to_lookalike"):
			msg := fmt.Sprintf("Outgoing transfer (%s %s) was sent to a lookalike address (%s) matching an earlier counterparty.", tx.Amount, sym, tx.Counterparty)
			if tx.Failed {
				msg = fmt.Sprintf("Failed outgoing transfer (%s %s) targeted a lookalike address (%s) matching an earlier counterparty — do not retry to this address.", tx.Amount, sym, tx.Counterparty)
			}
			cand = txAlertCand{
				prio: 3,
				alert: payAlert{
					Severity: "critical",
					Code:     "sent_to_lookalike",
					Message:  msg,
					TxHash:   tx.TxHash,
				},
			}
		case slices.Contains(tx.Flags, "counterparty_listed"):
			listedAddr := tx.Counterparty
			if tx.flaggedCounterparty != "" {
				listedAddr = tx.flaggedCounterparty
			}
			listDesc := formatListedSources(tx.CounterpartyHits)
			dirVerb := "from"
			if tx.Direction == "out" {
				dirVerb = "to"
			}
			note := ""
			if slices.Contains(tx.Flags, "zero_value") {
				note = " (zero-value transfer — may be forged without sender signature)"
			}
			cand = txAlertCand{
				prio: 2,
				alert: payAlert{
					Severity: "critical",
					Code:     "counterparty_listed",
					Message:  fmt.Sprintf("Transfer (%s %s) %s listed counterparty %s (%s) in the last 24h%s.", tx.Amount, sym, dirVerb, listedAddr, listDesc, note),
					TxHash:   tx.TxHash,
					Address:  listedAddr,
				},
			}
		case slices.Contains(tx.Flags, "lookalike") || slices.Contains(tx.Flags, "lookalike_known"):
			poisonAddr := tx.Counterparty
			if tx.flaggedLookalike != "" {
				poisonAddr = tx.flaggedLookalike
			}
			cand = txAlertCand{
				prio: 1,
				alert: payAlert{
					Severity: "warning",
					Code:     "poisoning_received",
					Message:  fmt.Sprintf("Address poisoning attempt (%s %s) involving lookalike counterparty %s in the last 24h.", tx.Amount, sym, poisonAddr),
					TxHash:   tx.TxHash,
				},
			}
		default:
			continue
		}
		existing, seen := txAlerts[tx.TxHash]
		if !seen {
			txAlertOrder = append(txAlertOrder, tx.TxHash)
			txAlerts[tx.TxHash] = cand
		} else if cand.prio > existing.prio {
			txAlerts[tx.TxHash] = cand
		}
	}
	for _, h := range txAlertOrder {
		alerts = append(alerts, txAlerts[h].alert)
	}

	var sources []riskSource
	switch network {
	case "btc":
		btcHosts := hostsOf(esploraAPIBases()...)
		src := riskSource{ID: "mempool", Status: "ok", Hosts: btcHosts}
		if headsErr != nil {
			src.Status, src.Error = "error", headsErr.Error()
		} else if recentErr != nil {
			src.Status, src.Error = "error", recentErr.Error()
		}
		sources = append(sources, src)
	case "sol":
		solHosts := hostsOf(rpcs...)
		src := riskSource{ID: "solana_rpc", Status: "ok", Hosts: solHosts}
		if headsErr != nil {
			src.Status, src.Error = "error", headsErr.Error()
		} else if recentErr != nil {
			src.Status, src.Error = "error", recentErr.Error()
		}
		sources = append(sources, src)
		if checkFreeze {
			fSrc := riskSource{ID: "issuer_freeze", Status: "ok", Hosts: solHosts}
			if freezeErrCode != "" {
				fSrc.Status, fSrc.Error = "error", freezeErrCode
			}
			sources = append(sources, fSrc)
		}
	case "tron":
		tronHosts := hostsOf(tronGridBaseURL)
		src := riskSource{ID: "trongrid", Status: "ok", Hosts: tronHosts}
		if headsErr != nil {
			src.Status, src.Error = "error", headsErr.Error()
		} else if recentErr != nil {
			src.Status, src.Error = "error", recentErr.Error()
		}
		sources = append(sources, src)
		if checkFreeze {
			fSrc := riskSource{ID: "issuer_freeze", Status: "ok", Hosts: tronHosts}
			if freezeErrCode != "" {
				fSrc.Status, fSrc.Error = "error", freezeErrCode
			}
			sources = append(sources, fSrc)
		}
		pSrc := riskSource{ID: "tron_permission", Status: "ok", Hosts: tronHosts}
		if tronPermErr != "" {
			pSrc.Status, pSrc.Error = "error", tronPermErr
		}
		sources = append(sources, pSrc)
	default:
		rpcHosts := hostsOf(rpcs...)
		src := riskSource{ID: "rpc", Status: "ok", Hosts: rpcHosts}
		if headsErr != nil {
			src.Status, src.Error = "error", headsErr.Error()
		} else if unsettledErr != nil {
			src.Status, src.Error = "error", unsettledErr.Error()
		}
		sources = append(sources, src)
		if asset == "ETH" {
			bSrc := riskSource{ID: "blockscout", Status: "ok", Hosts: hostsOf(bsURL)}
			if recentErr != nil {
				bSrc.Status, bSrc.Error = "error", recentErr.Error()
			}
			sources = append(sources, bSrc)
		}
		if checkFreeze {
			fSrc := riskSource{ID: "issuer_freeze", Status: "ok", Hosts: rpcHosts}
			if freezeErrCode != "" {
				fSrc.Status, fSrc.Error = "error", freezeErrCode
			}
			sources = append(sources, fSrc)
		}
		if eip7702Chains[network] {
			eipHosts := slices.Clone(rpcHosts)
			if ownCode.Kind == evmCodeDelegated && bsURL != "" {
				for _, h := range hostsOf(bsURL) {
					if !slices.Contains(eipHosts, h) {
						eipHosts = append(eipHosts, h)
					}
				}
			}
			cSrc := riskSource{ID: "eip7702", Status: "ok", Hosts: eipHosts}
			switch {
			case ownCodeErr != "":
				cSrc.Status, cSrc.Error = "error", ownCodeErr
			case delegateBSCode != "":
				cSrc.Status, cSrc.Error = "error", delegateBSCode
			case delegateLocalErr != nil:
				cSrc.Status, cSrc.Error = "error", "unavailable"
			}
			sources = append(sources, cSrc)
		}
	}

	localSrc := riskSource{ID: "local", Status: "ok"}
	if localErr != nil {
		localSrc.Status, localSrc.Error = "error", "unavailable"
	}
	sources = append(sources, localSrc)

	if balanceRows == nil {
		balanceRows = []payBalanceRow{}
	}
	var balErrStr string
	if len(balanceRows) > 0 {
		allFailed := true
		for _, r := range balanceRows {
			if r.Error == "" {
				allFailed = false
				break
			}
		}
		if allFailed {
			balErrStr = balanceRows[0].Error
		}
	}

	writeJSON(w, payLiveResponse{
		Asset:           asset,
		Network:         network,
		NetworkLabel:    chains[network].Label,
		Address:         addr,
		ChecksumWarning: checksumWarn,
		AsOf:            now.Format(time.RFC3339),
		Heads:           heads,
		Balance:         balanceRows,
		BalanceError:    balErrStr,
		Latest:          latest,
		HistoryWarm:     hasHistCache && !staleHist,
		Alerts:          alerts,
		Sources:         sources,
	})
}

func (h *APIHandler) loadAndCachePayHistory(
	ctx context.Context,
	histKey, asset, network, addr, bsURL string,
	rpcs []string,
	solHeads payHeads,
	now time.Time,
	freshTTL, bgRefreshTTL time.Duration,
	expectedHashes []string,
) (*cachedPayHistory, error) {
	if len(expectedHashes) == 0 && h.cache != nil {
		if cached, ok := h.cache.Get(histKey); ok {
			if entry, ok := cached.(*cachedPayHistory); ok && !entry.isStaleForHistory(now) && !entry.isStaleForLiveBg(now) {
				return entry, nil
			}
		}
	}
	since := now.Add(-payHistoryWindow).Truncate(time.Second)
	v, err, _ := h.sf.Do(histKey, func() (any, error) {
		if len(expectedHashes) == 0 && h.cache != nil {
			if cached, ok := h.cache.Get(histKey); ok {
				if entry, ok := cached.(*cachedPayHistory); ok && !entry.isStaleForHistory(now) && !entry.isStaleForLiveBg(now) {
					return entry, nil
				}
			}
		}
		var (
			rawTxs []payTx
			scope  payHistoryScope
			err    error
		)
		switch network {
		case "btc":
			rawTxs, scope, err = fetchBTCHistory(ctx, addr, since)
		case "sol":
			rawTxs, scope, err = fetchSolanaHistory(ctx, h.cache, rpcs, asset, addr, since, solHeads)
		case "tron":
			rawTxs, scope, err = fetchTronHistory(ctx, asset, addr, since)
		default:
			rawTxs, scope, err = fetchEVMHistory(ctx, bsURL, asset, network, addr, since)
		}
		if err != nil {
			if h.cache != nil {
				if prevRaw, ok := h.cache.Get(histKey); ok {
					if prev, ok := prevRaw.(*cachedPayHistory); ok && prev != nil {
						failedAt := time.Now().UTC()
						retryWindow := min(freshTTL, payHistoryMinStaleRetryWindow)
						retainTTL := max(bgRefreshTTL, payHistoryRetainTTL)
						if remTTL, stillValid := prev.remainingRetainTTL(failedAt, retainTTL); stillValid {
							backoffCopy := *prev
							backoffCopy.bgFreshUntil = failedAt.Add(retryWindow)
							backoffCopy.retryAfter = failedAt.Add(retryWindow)
							h.cache.SetWithTTL(histKey, &backoffCopy, remTTL)
						} else {
							h.cache.Delete(histKey)
						}
					}
				}
			}
			return &cachedPayHistory{
				txs:   clonePayTxs(rawTxs),
				scope: scope,
				since: since.Format(time.RFC3339),
			}, err
		}
		stillMissingExpected := false
		if len(expectedHashes) > 0 {
			gotSet := make(map[string]struct{}, len(rawTxs))
			for i := range rawTxs {
				gotSet[strings.ToLower(rawTxs[i].TxHash)] = struct{}{}
			}
			for _, exp := range expectedHashes {
				if _, ok := gotSet[exp]; !ok {
					stillMissingExpected = true
					break
				}
			}
		}
		refreshedAt := time.Now().UTC()
		retryWindow := min(freshTTL, payHistoryMinStaleRetryWindow)
		retainTTL := max(bgRefreshTTL, payHistoryRetainTTL)
		entry := &cachedPayHistory{
			txs:           clonePayTxs(rawTxs),
			scope:         scope,
			since:         since.Format(time.RFC3339),
			freshUntil:    refreshedAt.Add(freshTTL),
			bgFreshUntil:  refreshedAt.Add(bgRefreshTTL),
			retryAfter:    refreshedAt.Add(retryWindow),
			retainedUntil: refreshedAt.Add(retainTTL),
			invalidated:   stillMissingExpected,
		}
		if h.cache != nil {
			h.cache.SetWithTTL(histKey, entry, retainTTL)
		}
		return entry, nil
	})
	var histEntry *cachedPayHistory
	if v != nil {
		histEntry = v.(*cachedPayHistory)
	}
	return histEntry, err
}

func (h *APIHandler) PaymentCheckHistory(w http.ResponseWriter, r *http.Request) {
	asset, network, addr, checksumWarn, ok := parsePaymentCheckParams(w, r)
	if !ok {
		return
	}

	bgCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), payTronHistoryTimeout)
	defer cancel()

	now := time.Now().UTC()
	since := now.Add(-payHistoryWindow).Truncate(time.Second)
	bsURL := h.payBlockscoutURL(network)
	rpcs := h.payRPCs(network)
	store := h.payRiskStore()
	histKey := "pay:hist:" + network + ":" + asset + ":" + addr
	freshTTL := payHistoryCacheTTL
	bgRefreshTTL := payHistoryBgRefreshTTL

	var (
		histEntry *cachedPayHistory
		histErr   error
		heads     payHeads
		headsErr  error
	)

	fetchHist := func(solHeads payHeads) {
		histEntry, histErr = h.loadAndCachePayHistory(bgCtx, histKey, asset, network, addr, bsURL, rpcs, solHeads, now, freshTTL, bgRefreshTTL, nil)
	}

	if network == "sol" {
		// Solana fetches heads first so finalized slot cache TTL (S1) applies to getTransaction calls.
		heads, headsErr = h.getPayHeads(bgCtx, network)
		fetchHist(heads)
	} else {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			fetchHist(payHeads{})
		}()
		go func() {
			defer wg.Done()
			heads, headsErr = h.getPayHeads(bgCtx, network)
		}()
		wg.Wait()
	}

	var (
		txs      []payTx
		scope    payHistoryScope
		sinceStr = since.Format(time.RFC3339)
	)
	if histEntry != nil {
		txs = clonePayTxs(histEntry.txs)
		scope = histEntry.scope
		if histEntry.since != "" {
			sinceStr = histEntry.since
		}
	} else {
		txs = []payTx{}
	}

	classifyPayTxs(txs, network, heads, now.Unix())
	localErr := applyLocalHits(bgCtx, store, network, txs)
	applyFlags(txs, asset, chains[network].Family)

	var sources []riskSource
	switch network {
	case "btc":
		src := riskSource{ID: "mempool", Status: "ok", Hosts: hostsOf(esploraAPIBases()...)}
		if histErr != nil {
			src.Status, src.Error = "error", histErr.Error()
		} else if headsErr != nil {
			src.Status, src.Error = "error", headsErr.Error()
		}
		sources = append(sources, src)
	case "sol":
		src := riskSource{ID: "solana_rpc", Status: "ok", Hosts: hostsOf(rpcs...)}
		if histErr != nil {
			src.Status, src.Error = "error", histErr.Error()
		} else if headsErr != nil {
			src.Status, src.Error = "error", headsErr.Error()
		}
		sources = append(sources, src)
	case "tron":
		src := riskSource{ID: "trongrid", Status: "ok", Hosts: hostsOf(tronGridBaseURL)}
		if histErr != nil {
			src.Status, src.Error = "error", histErr.Error()
		} else if headsErr != nil {
			src.Status, src.Error = "error", headsErr.Error()
		}
		sources = append(sources, src)
	default:
		bSrc := riskSource{ID: "blockscout", Status: "ok", Hosts: hostsOf(bsURL)}
		if histErr != nil {
			bSrc.Status, bSrc.Error = "error", histErr.Error()
		}
		sources = append(sources, bSrc)

		rSrc := riskSource{ID: "rpc", Status: "ok", Hosts: hostsOf(rpcs...)}
		if headsErr != nil {
			rSrc.Status, rSrc.Error = "error", headsErr.Error()
		}
		sources = append(sources, rSrc)
	}

	localSrc := riskSource{ID: "local", Status: "ok"}
	if localErr != nil {
		localSrc.Status, localSrc.Error = "error", "unavailable"
	}
	sources = append(sources, localSrc)

	writeJSON(w, payHistoryResponse{
		Asset:           asset,
		Network:         network,
		Address:         addr,
		ChecksumWarning: checksumWarn,
		AsOf:            now.Format(time.RFC3339),
		Since:           sinceStr,
		Txs:             txs,
		Scope:           scope,
		Sources:         sources,
	})
}
