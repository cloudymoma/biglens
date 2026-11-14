package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"sync"
	"time"
)

type issuerFreezeState struct {
	Token    string // registry Label, e.g. "USDT", "USD₮0", "USDC"
	Contract string
	Frozen   bool
}

var freezeSelectorSignatures = map[string]string{
	"e47d6060": "isBlackListed(address)",
	"fe575a87": "isBlacklisted(address)",
	"fbac3951": "isBlocked(address)",
}

func evmRPCErrCode(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		return upstreamErrCode(err)
	}
	msg := err.Error()
	if _, after, ok := strings.Cut(msg, "upstream status "); ok {
		code := strings.TrimSpace(after)
		if code == "429" {
			return "rate_limited"
		}
		return "upstream_http_" + code
	}
	return "bad_response"
}

func evmFreezeCallOnce(ctx context.Context, rpcURL, contract, freezeSel, addr string) (bool, string) {
	data := "0x" + strings.TrimPrefix(freezeSel, "0x") + strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(addr), "0x")
	res, err := evmRPC(ctx, rpcURL, "eth_call", map[string]string{"to": contract, "data": data}, "latest")
	if err != nil {
		return false, evmRPCErrCode(err)
	}
	return parseBool32Hex(res)
}

func checkEVMContractFreeze(ctx context.Context, rpcs []string, contract, freezeSel, addr string) (bool, string) {
	return evmRPCFailover(ctx, rpcs, func(actx context.Context, rpcURL string) (bool, string) {
		return evmFreezeCallOnce(actx, rpcURL, contract, freezeSel, addr)
	})
}

// evmRPCFailover tries each RPC in order and returns the first definitive
// answer (empty error code), otherwise the last error code. When ctx has a
// deadline, the remaining budget is split evenly over the RPCs still to try,
// so a first node that hangs cannot use up the whole budget before failover.
// Shared by the issuer-freeze and EIP-7702 checks.
func evmRPCFailover[T any](ctx context.Context, rpcs []string, call func(ctx context.Context, rpcURL string) (T, string)) (T, string) {
	var zero T
	if len(rpcs) == 0 {
		return zero, "unavailable"
	}
	deadline, hasDeadline := ctx.Deadline()
	code := "unavailable"
	for i, u := range rpcs {
		actx := ctx
		var acancel context.CancelFunc = func() {}
		if hasDeadline {
			per := time.Until(deadline) / time.Duration(len(rpcs)-i)
			actx, acancel = context.WithTimeout(ctx, per)
		}
		v, c := call(actx, u)
		acancel()
		if c == "" {
			return v, ""
		}
		code = c
		if ctx.Err() != nil {
			return zero, "timeout"
		}
	}
	return zero, code
}

func checkTronContractFreeze(ctx context.Context, contract, freezeSel, addr string) (bool, string) {
	hex20, err := tronBase58ToHex(addr)
	if err != nil {
		return false, "bad_request"
	}
	fnSig := freezeSelectorSignatures[freezeSel]
	if fnSig == "" {
		fnSig = "isBlackListed(address)"
	}
	payload, err := json.Marshal(map[string]any{
		"owner_address":     addr,
		"contract_address":  contract,
		"function_selector": fnSig,
		"parameter":         strings.Repeat("0", 24) + hex20,
		"visible":           true,
	})
	if err != nil {
		return false, "bad_request"
	}
	body, code := tronGridDo(ctx, "POST", "/wallet/triggerconstantcontract", payload)
	if code != "" {
		return false, code
	}
	var parsed struct {
		Result struct {
			Result bool `json:"result"`
		} `json:"result"`
		ConstantResult []string `json:"constant_result"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || !parsed.Result.Result || len(parsed.ConstantResult) == 0 {
		return false, "bad_response"
	}
	raw := strings.TrimSpace(parsed.ConstantResult[0])
	if !strings.HasPrefix(strings.ToLower(raw), "0x") {
		raw = "0x" + raw
	}
	return parseBool32Hex(raw)
}

// checkIssuerFreeze checks whether addr is currently frozen by any registry
// contract with a FreezeSel on chain. When assetFilter is empty, all assets on
// chain are checked (Address Risk); otherwise only that asset (Payment Check).
// Any non-32-byte-boolean response, RPC error, or timeout returns an error
// code and never "not frozen".
func checkIssuerFreeze(ctx context.Context, chain, addr, assetFilter string, rpcs []string) ([]issuerFreezeState, string) {
	info, ok := chains[chain]
	if !ok {
		return nil, "bad_request"
	}
	var toks []registryToken
	for _, t := range registryTokens {
		if t.Network == chain && t.FreezeSel != "" && (assetFilter == "" || t.Asset == assetFilter) {
			toks = append(toks, t)
		}
	}
	if len(toks) == 0 {
		return nil, ""
	}
	ctx, cancel := context.WithTimeout(ctx, riskSourceTimeout)
	defer cancel()

	switch info.Family {
	case familyEVM:
		if len(rpcs) == 0 {
			return nil, "unavailable"
		}
		states := make([]issuerFreezeState, len(toks))
		codes := make([]string, len(toks))
		var wg sync.WaitGroup
		for i, tok := range toks {
			wg.Add(1)
			go func() {
				defer wg.Done()
				frozen, c := checkEVMContractFreeze(ctx, rpcs, tok.Contract, tok.FreezeSel, addr)
				states[i] = issuerFreezeState{Token: tok.Label, Contract: tok.Contract, Frozen: frozen}
				codes[i] = c
			}()
		}
		wg.Wait()
		for _, c := range codes {
			if c != "" {
				return nil, c
			}
		}
		return states, ""

	case familyTron:
		states := make([]issuerFreezeState, 0, len(toks))
		for _, tok := range toks {
			frozen, c := checkTronContractFreeze(ctx, tok.Contract, tok.FreezeSel, addr)
			if c != "" {
				return nil, c
			}
			states = append(states, issuerFreezeState{Token: tok.Label, Contract: tok.Contract, Frozen: frozen})
		}
		return states, ""

	case familySol:
		if len(rpcs) == 0 {
			return nil, "unavailable"
		}
		// Issuers freeze token accounts, not owners, and a wallet may hold the
		// token outside its canonical ATA. getTokenAccountsByOwner sees every
		// account but is an indexed call some public nodes refuse (publicnode
		// returns 403), so it gets half the budget and the canonical-ATA check
		// below remains the fallback.
		if states, ok := checkSolanaFreezeAllAccounts(ctx, rpcs, addr, toks); ok {
			return states, ""
		}
		return checkIssuerFreezeCanonicalSolana(ctx, rpcs, addr, toks)

	default:
		return nil, ""
	}
}

// issuerFreezeClues converts live freeze states into critical clues,
// deduplicating against local stablecoin freeze history on Ethereum and TRON
// when the local database already records the same token as currently frozen.
func issuerFreezeClues(chain string, live []issuerFreezeState, localStates []stablecoinState, asOf string) []riskClue {
	localFrozen := map[string]bool{}
	if chain == "eth" || chain == "tron" {
		for _, st := range localStates {
			if st.Action == "freeze" || st.Action == "destroy" {
				localFrozen[st.Token] = true
			}
		}
	}
	info := chains[chain]
	var out []riskClue
	for _, st := range live {
		if !st.Frozen {
			continue
		}
		if (chain == "eth" || chain == "tron") && localFrozen[st.Token] {
			continue
		}
		out = append(out, riskClue{
			Severity: sevCritical,
			Source:   "issuer_freeze",
			Token:    st.Token,
			Code:     "issuer_frozen_live",
			Title:    fmt.Sprintf("Currently frozen by the %s contract (live check)", st.Token),
			AsOf:     asOf,
			RefURL:   fmt.Sprintf(info.AddressURL, st.Contract),
		})
	}
	return out
}

type solanaOwnedAccount struct {
	Pubkey          string
	State           string
	Owner           string
	Delegate        string
	DelegatedAmount *big.Int
	HasDelegatedAmt bool
	ConfirmedAmount *big.Int
}

// checkSolanaFreezeAllAccounts reports a token as frozen when any of addr's
// token accounts for its mint is frozen. ok is false when any lookup failed.
func checkSolanaFreezeAllAccounts(ctx context.Context, rpcs []string, addr string, toks []registryToken) ([]issuerFreezeState, bool) {
	states, _, errCode := fetchSolanaOwnedAccountsByMint(ctx, rpcs, addr, toks)
	return states, errCode == ""
}

func fetchSolanaOwnedAccountsByMint(ctx context.Context, rpcs []string, addr string, toks []registryToken) ([]issuerFreezeState, [][]solanaOwnedAccount, string) {
	budget := riskSourceTimeout / 2
	if d, has := ctx.Deadline(); has {
		budget = time.Until(d) / 2
	}
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	states := make([]issuerFreezeState, len(toks))
	byTok := make([][]solanaOwnedAccount, len(toks))
	codes := make([]string, len(toks))
	var wg sync.WaitGroup
	for i, tok := range toks {
		wg.Add(1)
		go func(i int, tok registryToken) {
			defer wg.Done()
			res, code := solanaRPCFailover(ctx, rpcs, "getTokenAccountsByOwner", addr,
				map[string]string{"mint": tok.Contract},
				map[string]string{"encoding": "jsonParsed", "commitment": "confirmed"})
			if code != "" {
				codes[i] = code
				return
			}
			var parsed struct {
				Value []struct {
					Pubkey  string `json:"pubkey"`
					Account struct {
						Data struct {
							Parsed struct {
								Info struct {
									State           string `json:"state"`
									Owner           string `json:"owner"`
									Delegate        string `json:"delegate"`
									DelegatedAmount *struct {
										Amount string `json:"amount"`
									} `json:"delegatedAmount"`
									TokenAmount struct {
										Amount string `json:"amount"`
									} `json:"tokenAmount"`
								} `json:"info"`
							} `json:"parsed"`
						} `json:"data"`
					} `json:"account"`
				} `json:"value"`
			}
			if json.Unmarshal(res, &parsed) != nil {
				codes[i] = "bad_response"
				return
			}
			frozen := false
			accts := make([]solanaOwnedAccount, 0, len(parsed.Value))
			for _, v := range parsed.Value {
				info := v.Account.Data.Parsed.Info
				if info.State == "frozen" {
					frozen = true
				}
				item := solanaOwnedAccount{
					Pubkey:   strings.TrimSpace(v.Pubkey),
					State:    info.State,
					Owner:    displayContractName(info.Owner),
					Delegate: displayContractName(info.Delegate),
				}
				if info.DelegatedAmount != nil {
					item.HasDelegatedAmt = true
					if dn, ok := new(big.Int).SetString(strings.TrimSpace(info.DelegatedAmount.Amount), 10); ok {
						item.DelegatedAmount = dn
					}
				}
				if cn, ok := new(big.Int).SetString(strings.TrimSpace(info.TokenAmount.Amount), 10); ok {
					item.ConfirmedAmount = cn
				}
				accts = append(accts, item)
			}
			states[i] = issuerFreezeState{Token: tok.Label, Contract: tok.Contract, Frozen: frozen}
			byTok[i] = accts
		}(i, tok)
	}
	wg.Wait()
	for _, c := range codes {
		if c != "" {
			return nil, nil, c
		}
	}
	return states, byTok, ""
}

// checkSolanaFreezeAndAuxAccounts shares one getTokenAccountsByOwner call per
// mint on Solana Payment Check to compute live freeze states AND discover any
// non-canonical SPL token accounts (balances + active delegate approvals).
// When getTokenAccountsByOwner fails across all RPCs, it falls back to the
// canonical-ATA freeze check AND emits a degraded "<Token> (non-canonical)"
// balance row so "couldn't check non-canonical accounts" is never confused
// with "no non-canonical accounts exist".
func checkSolanaFreezeAndAuxAccounts(
	ctx context.Context,
	rpcs []string,
	addr, assetFilter string,
) ([]issuerFreezeState, []payBalanceRow, []solanaATAAuth, string) {
	var toks []registryToken
	for _, t := range registryTokens {
		if t.Network == "sol" && t.FreezeSel != "" && (assetFilter == "" || t.Asset == assetFilter) {
			toks = append(toks, t)
		}
	}
	if len(toks) == 0 {
		return nil, nil, nil, ""
	}
	if len(rpcs) == 0 {
		return nil, nil, nil, "unavailable"
	}
	fCtx, cancel := context.WithTimeout(ctx, riskSourceTimeout)
	defer cancel()

	states, byTok, byOwnerErr := fetchSolanaOwnedAccountsByMint(fCtx, rpcs, addr, toks)
	if byOwnerErr != "" {
		states, code := checkIssuerFreezeCanonicalSolana(fCtx, rpcs, addr, toks)
		degradedAux := make([]payBalanceRow, len(toks))
		for i, tok := range toks {
			degradedAux[i] = payBalanceRow{
				Label:    tok.Label + " (non-canonical)",
				Contract: tok.Contract,
				Tier:     tok.Tier,
				Error:    byOwnerErr,
			}
		}
		return states, degradedAux, nil, code
	}

	var auxRows []payBalanceRow
	var auxAuths []solanaATAAuth
	for i, tok := range toks {
		canonicalATA, err := deriveSolanaATA(addr, tok.Contract)
		if err != nil {
			continue
		}
		var auxPubkeys []string
		auxConf := big.NewInt(0)
		for _, acc := range byTok[i] {
			if acc.Pubkey == "" || acc.Pubkey == canonicalATA {
				continue
			}
			auxPubkeys = append(auxPubkeys, acc.Pubkey)
			if acc.ConfirmedAmount != nil {
				auxConf.Add(auxConf, acc.ConfirmedAmount)
			}
			if acc.Delegate != "" && acc.Delegate != addr {
				auxAuths = append(auxAuths, solanaATAAuth{
					Initialized:     true,
					IsNonCanonical:  true,
					Token:           tok.Label,
					Decimals:        tok.Decimals,
					ATA:             acc.Pubkey,
					Owner:           acc.Owner,
					Delegate:        acc.Delegate,
					DelegatedAmount: acc.DelegatedAmount,
					HasDelegatedAmt: acc.HasDelegatedAmt,
				})
			}
		}
		if len(auxPubkeys) == 0 {
			continue
		}
		var (
			auxFin, auxProc *big.Int
			finCode, prCode string
			wg              sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			auxFin, finCode = fetchSolanaMultiAccountSum(fCtx, rpcs, auxPubkeys, "finalized")
		}()
		go func() {
			defer wg.Done()
			auxProc, prCode = fetchSolanaMultiAccountSum(fCtx, rpcs, auxPubkeys, "processed")
		}()
		wg.Wait()

		auxContract := tok.Contract
		if len(auxPubkeys) == 1 {
			auxContract = auxPubkeys[0]
		}
		label := tok.Label + " (non-canonical)"
		errCode := finCode
		if errCode == "" {
			errCode = prCode
		}
		if errCode != "" {
			auxRows = append(auxRows, payBalanceRow{
				Label:    label,
				Contract: auxContract,
				Tier:     tok.Tier,
				Error:    errCode,
			})
			continue
		}
		if auxFin.Sign() > 0 || auxConf.Sign() > 0 || auxProc.Sign() > 0 {
			auxRows = append(auxRows, payBalanceRow{
				Label:       label,
				Contract:    auxContract,
				Tier:        tok.Tier,
				Finalized:   formatUnits(auxFin, tok.Decimals),
				SafeDelta:   formatSignedUnits(new(big.Int).Sub(auxConf, auxFin), tok.Decimals),
				LatestDelta: formatSignedUnits(new(big.Int).Sub(auxProc, auxConf), tok.Decimals),
			})
		}
	}
	return states, auxRows, auxAuths, ""
}

func checkIssuerFreezeCanonicalSolana(ctx context.Context, rpcs []string, addr string, toks []registryToken) ([]issuerFreezeState, string) {
	atas := make([]string, len(toks))
	for i, tok := range toks {
		ata, err := deriveSolanaATA(addr, tok.Contract)
		if err != nil {
			return nil, "bad_request"
		}
		atas[i] = ata
	}
	res, c := solanaRPCFailover(ctx, rpcs, "getMultipleAccounts", atas, map[string]string{
		"encoding":   "jsonParsed",
		"commitment": "confirmed",
	})
	if c != "" {
		return nil, c
	}
	var parsed struct {
		Value []*struct {
			Data struct {
				Parsed struct {
					Info struct {
						State string `json:"state"`
					} `json:"info"`
				} `json:"parsed"`
			} `json:"data"`
		} `json:"value"`
	}
	if err := json.Unmarshal(res, &parsed); err != nil || len(parsed.Value) != len(toks) {
		return nil, "bad_response"
	}
	states := make([]issuerFreezeState, len(toks))
	for i, tok := range toks {
		frozen := parsed.Value[i] != nil && parsed.Value[i].Data.Parsed.Info.State == "frozen"
		states[i] = issuerFreezeState{Token: tok.Label, Contract: tok.Contract, Frozen: frozen}
	}
	return states, ""
}
