package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func buildMetaplexMetadataBytes(name, symbol string) []byte {
	var out []byte
	out = append(out, 4)                   // key = MetadataV1
	out = append(out, make([]byte, 32)...) // update_authority
	out = append(out, make([]byte, 32)...) // mint
	lenBuf := make([]byte, 4)
	binary.LittleEndian.PutUint32(lenBuf, uint32(len(name)))
	out = append(out, lenBuf...)
	out = append(out, []byte(name)...)
	binary.LittleEndian.PutUint32(lenBuf, uint32(len(symbol)))
	out = append(out, lenBuf...)
	out = append(out, []byte(symbol)...)
	return out
}

func TestSolanaSignaturesRequestUsesConfirmedCommitment(t *testing.T) {
	const walletAddr = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"

	var (
		mu          sync.Mutex
		commitments []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		if req.Method == "getSignaturesForAddress" {
			var cfg struct {
				Commitment string `json:"commitment"`
			}
			_ = json.Unmarshal(req.Params[1], &cfg)
			mu.Lock()
			commitments = append(commitments, cfg.Commitment)
			mu.Unlock()
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	_, err := fetchSolanaRecent(context.Background(), nil, []string{srv.URL}, "USDC", walletAddr, payHeads{Finalized: 454800000})
	if err != nil {
		t.Fatalf("fetchSolanaRecent error: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(commitments) != 2 {
		t.Fatalf("getSignaturesForAddress calls = %d, want 2 (officialATA + wallet owner)", len(commitments))
	}
	for i, c := range commitments {
		if c != "confirmed" {
			t.Errorf("call[%d] commitment = %q, want \"confirmed\" (B1)", i, c)
		}
	}
}

func TestSolanaSPLCounterpartyMapsTokenAccountToWalletOwnerIncludingZeroPoisoning(t *testing.T) {
	const (
		victimOwner   = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		legitOwner    = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
		poisonerOwner = "9WzDXwBb1111111111111111111111111111111tAWWM"
		victimATA     = "ERbwSojYctddRjySVYiBw9TXgqAWw2nTeA2zQR9oB95i"
		legitATA      = "5Q544fKrFoe6tsEbD7S8EmxGTJYAKtTVhAW5Q5pge4j1"
		poisonerATA   = "7xKXtg2CW87d97TXJSDpbD5jBkheTqA83TZRuJosgAsU"
		usdcMint      = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		switch req.Method {
		case "getSignaturesForAddress":
			var target string
			_ = json.Unmarshal(req.Params[0], &target)
			if target == victimATA {
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[
					{"signature":"sig_poison_zero","slot":454800200,"blockTime":1791447000,"err":null},
					{"signature":"sig_legit_in","slot":454800100,"blockTime":1791446400,"err":null}
				]}`))
			} else {
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
			}
		case "getTransaction":
			var sig string
			_ = json.Unmarshal(req.Params[0], &sig)
			switch sig {
			case "sig_legit_in":
				// Legit 100 USDC transfer from legitATA (owner legitOwner) -> victimATA (owner victimOwner).
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
					"slot":454800100,
					"blockTime":1791446400,
					"transaction":{"message":{
						"accountKeys":["` + legitOwner + `","` + legitATA + `","` + victimATA + `","` + solanaTokenProgramID + `"],
						"instructions":[{
							"program":"spl-token",
							"parsed":{"type":"transferChecked","info":{
								"source":"` + legitATA + `",
								"destination":"` + victimATA + `",
								"authority":"` + legitOwner + `",
								"mint":"` + usdcMint + `",
								"tokenAmount":{"amount":"100000000","decimals":6}
							}}
						}]
					}},
					"meta":{
						"err":null,
						"preTokenBalances":[
							{"accountIndex":1,"mint":"` + usdcMint + `","owner":"` + legitOwner + `","uiTokenAmount":{"amount":"200000000","decimals":6}},
							{"accountIndex":2,"mint":"` + usdcMint + `","owner":"` + victimOwner + `","uiTokenAmount":{"amount":"0","decimals":6}}
						],
						"postTokenBalances":[
							{"accountIndex":1,"mint":"` + usdcMint + `","owner":"` + legitOwner + `","uiTokenAmount":{"amount":"100000000","decimals":6}},
							{"accountIndex":2,"mint":"` + usdcMint + `","owner":"` + victimOwner + `","uiTokenAmount":{"amount":"100000000","decimals":6}}
						]
					}
				}}`))
			case "sig_poison_zero":
				// 0 USDC transfer from poisonerATA (owner poisonerOwner) -> victimATA (owner victimOwner).
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
					"slot":454800200,
					"blockTime":1791447000,
					"transaction":{"message":{
						"accountKeys":["` + poisonerOwner + `","` + poisonerATA + `","` + victimATA + `","` + solanaTokenProgramID + `"],
						"instructions":[{
							"program":"spl-token",
							"parsed":{"type":"transferChecked","info":{
								"source":"` + poisonerATA + `",
								"destination":"` + victimATA + `",
								"authority":"` + poisonerOwner + `",
								"mint":"` + usdcMint + `",
								"tokenAmount":{"amount":"0","decimals":6}
							}}
						}]
					}},
					"meta":{
						"err":null,
						"preTokenBalances":[
							{"accountIndex":1,"mint":"` + usdcMint + `","owner":"` + poisonerOwner + `","uiTokenAmount":{"amount":"0","decimals":6}},
							{"accountIndex":2,"mint":"` + usdcMint + `","owner":"` + victimOwner + `","uiTokenAmount":{"amount":"100000000","decimals":6}}
						],
						"postTokenBalances":[
							{"accountIndex":1,"mint":"` + usdcMint + `","owner":"` + poisonerOwner + `","uiTokenAmount":{"amount":"0","decimals":6}},
							{"accountIndex":2,"mint":"` + usdcMint + `","owner":"` + victimOwner + `","uiTokenAmount":{"amount":"100000000","decimals":6}}
						]
					}
				}}`))
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	txs, err := fetchSolanaRecent(context.Background(), nil, []string{srv.URL}, "USDC", victimOwner, payHeads{Finalized: 454800300})
	if err != nil {
		t.Fatalf("fetchSolanaRecent error: %v", err)
	}
	if len(txs) != 2 {
		t.Fatalf("len(txs) = %d, want 2: %+v", len(txs), txs)
	}
	// Newest (slot 454800200): 0 USDC poisoning -> Counterparty MUST be poisonerOwner (wallet owner, NOT poisonerATA, B6).
	if txs[0].TxHash != "sig_poison_zero" || txs[0].Amount != "0" || txs[0].Counterparty != poisonerOwner || txs[0].TokenTier != tierNative {
		t.Fatalf("txs[0] (0-val poison) = %+v, want Counterparty=%s Amount=0 tierNative", txs[0], poisonerOwner)
	}
	// Older (slot 454800100): 100 USDC legit -> Counterparty MUST be legitOwner (wallet owner, NOT legitATA, B6).
	if txs[1].TxHash != "sig_legit_in" || txs[1].Amount != "100" || txs[1].Counterparty != legitOwner || txs[1].TokenTier != tierNative {
		t.Fatalf("txs[1] (legit in) = %+v, want Counterparty=%s Amount=100 tierNative", txs[1], legitOwner)
	}
}

func TestSolanaSOLIgnoresSwapBalanceDeltaWithoutSystemTransfer(t *testing.T) {
	const (
		userAddr = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		peerAddr = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		switch req.Method {
		case "getSignaturesForAddress":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[
				{"signature":"sig_swap_only","slot":454800500,"blockTime":1791448000,"err":null},
				{"signature":"sig_sys_transfer","slot":454800400,"blockTime":1791447500,"err":null}
			]}`))
		case "getTransaction":
			var sig string
			_ = json.Unmarshal(req.Params[0], &sig)
			switch sig {
			case "sig_swap_only":
				// Swap program alters preBalances/postBalances without any system transfer instruction -> must emit 0 rows (S4).
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
					"slot":454800500,
					"blockTime":1791448000,
					"transaction":{"message":{
						"accountKeys":["` + userAddr + `","JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4"],
						"instructions":[{"programId":"JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4","data":"base58data"}]
					}},
					"meta":{"err":null,"fee":5000,"preBalances":[2000000000,0],"postBalances":[999995000,1000000000]}
				}}`))
			case "sig_sys_transfer":
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
					"slot":454800400,
					"blockTime":1791447500,
					"transaction":{"message":{
						"accountKeys":["` + peerAddr + `","` + userAddr + `","` + solanaSystemProgramID + `"],
						"instructions":[{
							"program":"system",
							"parsed":{"type":"transfer","info":{"source":"` + peerAddr + `","destination":"` + userAddr + `","lamports":500000000}}
						}]
					}},
					"meta":{"err":null,"fee":5000,"preBalances":[1500005000,0,1],"postBalances":[1000000000,500000000,1]}
				}}`))
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	txs, err := fetchSolanaRecent(context.Background(), nil, []string{srv.URL}, "SOL", userAddr, payHeads{Finalized: 454800600})
	if err != nil {
		t.Fatalf("fetchSolanaRecent SOL error: %v", err)
	}
	if len(txs) != 1 || txs[0].TxHash != "sig_sys_transfer" || txs[0].Amount != "0.5" || txs[0].TokenTier != tierNative || txs[0].Counterparty != peerAddr {
		t.Fatalf("SOL txs = %+v, want only sig_sys_transfer (0.5 SOL native from peerAddr, swap ignored per S4)", txs)
	}
}

func TestSolanaCounterfeitDetectionViaMetaplexPDA(t *testing.T) {
	const (
		userAddr     = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		attackerAddr = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
		fakeMint     = "7vfCXTUXx5WJV5JADk17DUJ4ksgau7utNKj4b963voxs"
		attackerATA  = "5Q544fKrFoe6tsEbD7S8EmxGTJYAKtTVhAW5Q5pge4j1"
		userFakeATA  = "7xKXtg2CW87d97TXJSDpbD5jBkheTqA83TZRuJosgAsU"
	)

	fakeMetaB64 := base64.StdEncoding.EncodeToString(buildMetaplexMetadataBytes("Tether USD\x00\x00", "USD₮\x00\x00"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		switch req.Method {
		case "getSignaturesForAddress":
			var target string
			_ = json.Unmarshal(req.Params[0], &target)
			if target == userAddr {
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"signature":"sig_fake_usdt","slot":454800700,"blockTime":1791448500,"err":null}]}`))
			} else {
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
			}
		case "getTransaction":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
				"slot":454800700,
				"blockTime":1791448500,
				"transaction":{"message":{
					"accountKeys":["` + attackerAddr + `","` + attackerATA + `","` + userFakeATA + `","` + solanaTokenProgramID + `"],
					"instructions":[{
						"program":"spl-token",
						"parsed":{"type":"transferChecked","info":{
							"source":"` + attackerATA + `",
							"destination":"` + userFakeATA + `",
							"authority":"` + attackerAddr + `",
							"mint":"` + fakeMint + `",
							"tokenAmount":{"amount":"5000000000","decimals":6}
						}}
					}]
				}},
				"meta":{
					"err":null,
					"preTokenBalances":[
						{"accountIndex":1,"mint":"` + fakeMint + `","owner":"` + attackerAddr + `","uiTokenAmount":{"amount":"5000000000","decimals":6}},
						{"accountIndex":2,"mint":"` + fakeMint + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"0","decimals":6}}
					],
					"postTokenBalances":[
						{"accountIndex":1,"mint":"` + fakeMint + `","owner":"` + attackerAddr + `","uiTokenAmount":{"amount":"0","decimals":6}},
						{"accountIndex":2,"mint":"` + fakeMint + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"5000000000","decimals":6}}
					]
				}
			}}`))
		case "getMultipleAccounts":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454800800},"value":[{"data":["` + fakeMetaB64 + `","base64"]}]}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	txs, err := fetchSolanaRecent(context.Background(), NewCache(time.Minute), []string{srv.URL}, "USDT", userAddr, payHeads{Finalized: 454800800})
	if err != nil {
		t.Fatalf("fetchSolanaRecent fake token error: %v", err)
	}
	if len(txs) != 1 || txs[0].TokenTier != tierCounterfeit || txs[0].Amount != "5000" || txs[0].Counterparty != attackerAddr {
		t.Fatalf("fake token row = %+v, want tierCounterfeit 5000 from %s", txs, attackerAddr)
	}
}

func TestSolanaTxCacheTTLByFinality(t *testing.T) {
	const (
		userAddr = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		peerAddr = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	)

	var unfinTxCalls, finTxCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		switch req.Method {
		case "getSignaturesForAddress":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[
				{"signature":"sig_unfinalized","slot":454801050,"blockTime":1791449100,"err":null},
				{"signature":"sig_finalized","slot":454800950,"blockTime":1791449000,"err":null}
			]}`))
		case "getTransaction":
			var sig string
			_ = json.Unmarshal(req.Params[0], &sig)
			slot := uint64(454800950)
			if sig == "sig_unfinalized" {
				slot = 454801050
				unfinTxCalls.Add(1)
			} else {
				finTxCalls.Add(1)
			}
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
				"slot":` + jsonNumber(slot) + `,
				"blockTime":1791449000,
				"transaction":{"message":{
					"accountKeys":["` + peerAddr + `","` + userAddr + `","` + solanaSystemProgramID + `"],
					"instructions":[{"program":"system","parsed":{"type":"transfer","info":{"source":"` + peerAddr + `","destination":"` + userAddr + `","lamports":1000000}}}]
				}},
				"meta":{"err":null}
			}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	cache := NewCache(time.Minute)
	heads := payHeads{Latest: 454801060, Safe: 454801055, Finalized: 454801000}

	// First call populates sol:tx:<sig> cache entries:
	// - sig_finalized (454800950 <= 454801000) -> 10m TTL
	// - sig_unfinalized (454801050 > 454801000) -> 4s TTL (payRecentCacheTTL)
	_, err := fetchSolanaRecent(context.Background(), cache, []string{srv.URL}, "SOL", userAddr, heads)
	if err != nil {
		t.Fatalf("first fetchSolanaRecent error: %v", err)
	}
	if unfinTxCalls.Load() != 1 || finTxCalls.Load() != 1 {
		t.Fatalf("initial calls: unfin=%d fin=%d, want 1 and 1", unfinTxCalls.Load(), finTxCalls.Load())
	}

	// Immediate repeat hits both cache entries.
	_, err = fetchSolanaRecent(context.Background(), cache, []string{srv.URL}, "SOL", userAddr, heads)
	if err != nil {
		t.Fatalf("second fetchSolanaRecent error: %v", err)
	}
	if unfinTxCalls.Load() != 1 || finTxCalls.Load() != 1 {
		t.Fatalf("immediate repeat calls: unfin=%d fin=%d, want still 1 and 1", unfinTxCalls.Load(), finTxCalls.Load())
	}

	// Simulate cache expiry beyond payRecentCacheTTL (4s): unfinalized expires, finalized remains cached!
	cache.store.Range(func(k, v any) bool {
		e := v.(*cacheEntry)
		cache.store.Store(k, &cacheEntry{
			data:      e.data,
			expiresAt: e.expiresAt.Add(-5 * time.Second),
		})
		return true
	})

	_, err = fetchSolanaRecent(context.Background(), cache, []string{srv.URL}, "SOL", userAddr, heads)
	if err != nil {
		t.Fatalf("post-4s fetchSolanaRecent error: %v", err)
	}
	if unfinTxCalls.Load() != 2 || finTxCalls.Load() != 1 {
		t.Fatalf("after 5s advance: unfin=%d fin=%d, want unfin=2 (4s expired) and fin=1 (10m cached, S1)", unfinTxCalls.Load(), finTxCalls.Load())
	}
}

func jsonNumber(n uint64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestSolanaConcurrentParseCachedTxNoRace(t *testing.T) {
	const (
		userAddr = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		peerAddr = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
		userATA  = "ERbwSojYctddRjySVYiBw9TXgqAWw2nTeA2zQR9oB95i"
		peerATA  = "5Q544fKrFoe6tsEbD7S8EmxGTJYAKtTVhAW5Q5pge4j1"
		usdcMint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	)

	// PreTokenBalances intentionally has len=2, cap=4 so append(PreTokenBalances, PostTokenBalances...)
	// writes into shared backing storage if not cloned via slices.Concat!
	pre := make([]solTokenBalance, 2, 4)
	pre[0] = solTokenBalance{AccountIndex: 1, Mint: usdcMint, Owner: peerAddr}
	pre[1] = solTokenBalance{AccountIndex: 2, Mint: usdcMint, Owner: userAddr}
	post := []solTokenBalance{
		{AccountIndex: 1, Mint: usdcMint, Owner: peerAddr},
		{AccountIndex: 2, Mint: usdcMint, Owner: userAddr},
	}

	var tx solTxResult
	tx.Slot = 454800100
	bt := int64(1791446400)
	tx.BlockTime = &bt
	tx.Transaction.Message.AccountKeys = []solAccountKey{peerAddr, peerATA, userATA, solanaTokenProgramID}
	tx.Transaction.Message.Instructions = []solInstruction{{
		Program: "spl-token",
		Parsed:  json.RawMessage(`{"type":"transferChecked","info":{"source":"` + peerATA + `","destination":"` + userATA + `","authority":"` + peerAddr + `","mint":"` + usdcMint + `","tokenAmount":{"amount":"1000000","decimals":6}}}`),
	}}
	tx.Meta = &struct {
		Err               any               `json:"err"`
		Fee               uint64            `json:"fee"`
		PreBalances       []uint64          `json:"preBalances"`
		PostBalances      []uint64          `json:"postBalances"`
		PreTokenBalances  []solTokenBalance `json:"preTokenBalances"`
		PostTokenBalances []solTokenBalance `json:"postTokenBalances"`
		InnerInstructions []struct {
			Index        int              `json:"index"`
			Instructions []solInstruction `json:"instructions"`
		} `json:"innerInstructions"`
		LoadedAddresses *struct {
			Writable []string `json:"writable"`
			Readonly []string `json:"readonly"`
		} `json:"loadedAddresses"`
	}{
		PreTokenBalances:  pre,
		PostTokenBalances: post,
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				cp := tx // shallow struct copy just like cache retrieval
				rows := parseSolTxTransfers("sig_race", &cp, "USDC", userAddr)
				if len(rows) != 1 || rows[0].counterparty != peerAddr {
					t.Errorf("unexpected rows: %+v", rows)
				}
			}
		}()
	}
	wg.Wait()
}

// A lagging node behind a load balancer can return null for a signature that
// another node already confirmed; the incoming payment must not vanish from
// /live just because the first RPC was behind.
func TestSolanaTxDetailsRetriesNullOnNextRPC(t *testing.T) {
	const (
		userAddr = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		peerAddr = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	)
	sigsBody := `{"jsonrpc":"2.0","id":1,"result":[{"signature":"sig_new","slot":454801050,"blockTime":1791449100,"err":null}]}`
	rpcMethod := func(r *http.Request) string {
		var req struct {
			Method string `json:"method"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		return req.Method
	}
	lagging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch rpcMethod(r) {
		case "getSignaturesForAddress":
			w.Write([]byte(sigsBody))
		case "getTransaction":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer lagging.Close()
	synced := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rpcMethod(r) != "getTransaction" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
			"slot":454801050,"blockTime":1791449100,
			"transaction":{"message":{
				"accountKeys":["` + peerAddr + `","` + userAddr + `","` + solanaSystemProgramID + `"],
				"instructions":[{"program":"system","parsed":{"type":"transfer","info":{"source":"` + peerAddr + `","destination":"` + userAddr + `","lamports":1000000}}}]
			}},
			"meta":{"err":null}
		}}`))
	}))
	defer synced.Close()

	heads := payHeads{Latest: 454801060, Safe: 454801055, Finalized: 454801000}
	txs, err := fetchSolanaRecent(context.Background(), NewCache(time.Minute), []string{lagging.URL, synced.URL}, "SOL", userAddr, heads)
	if err != nil {
		t.Fatalf("fetchSolanaRecent error: %v", err)
	}
	if len(txs) != 1 || txs[0].TxHash != "sig_new" || txs[0].Direction != "in" || txs[0].Amount != "0.001" {
		t.Fatalf("txs = %+v, want the incoming sig_new transfer fetched from the second RPC", txs)
	}
}

// Token-2022 mints keep name/symbol in the mint's tokenMetadata extension
// instead of a Metaplex PDA; a fake "USD₮" minted that way must still be
// flagged as counterfeit rather than filed under unrelated tokens.
func TestSolanaCounterfeitDetectionViaToken2022Metadata(t *testing.T) {
	const (
		userAddr     = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		attackerAddr = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
		fakeMint     = "7vfCXTUXx5WJV5JADk17DUJ4ksgau7utNKj4b963voxs"
		attackerATA  = "5Q544fKrFoe6tsEbD7S8EmxGTJYAKtTVhAW5Q5pge4j1"
		userFakeATA  = "7xKXtg2CW87d97TXJSDpbD5jBkheTqA83TZRuJosgAsU"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		switch req.Method {
		case "getSignaturesForAddress":
			var target string
			_ = json.Unmarshal(req.Params[0], &target)
			if target == userAddr {
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"signature":"sig_fake_usdt","slot":454800700,"blockTime":1791448500,"err":null}]}`))
			} else {
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
			}
		case "getTransaction":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
				"slot":454800700,
				"blockTime":1791448500,
				"transaction":{"message":{
					"accountKeys":["` + attackerAddr + `","` + attackerATA + `","` + userFakeATA + `","` + solanaTokenProgramID + `"],
					"instructions":[{
						"program":"spl-token",
						"parsed":{"type":"transferChecked","info":{
							"source":"` + attackerATA + `",
							"destination":"` + userFakeATA + `",
							"authority":"` + attackerAddr + `",
							"mint":"` + fakeMint + `",
							"tokenAmount":{"amount":"5000000000","decimals":6}
						}}
					}]
				}},
				"meta":{
					"err":null,
					"preTokenBalances":[
						{"accountIndex":1,"mint":"` + fakeMint + `","owner":"` + attackerAddr + `","uiTokenAmount":{"amount":"5000000000","decimals":6}},
						{"accountIndex":2,"mint":"` + fakeMint + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"0","decimals":6}}
					],
					"postTokenBalances":[
						{"accountIndex":1,"mint":"` + fakeMint + `","owner":"` + attackerAddr + `","uiTokenAmount":{"amount":"0","decimals":6}},
						{"accountIndex":2,"mint":"` + fakeMint + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"5000000000","decimals":6}}
					]
				}
			}}`))
		case "getMultipleAccounts":
			var cfg struct {
				Encoding string `json:"encoding"`
			}
			_ = json.Unmarshal(req.Params[1], &cfg)
			if cfg.Encoding == "base64" {
				// No Metaplex metadata PDA: the mint stores its symbol inline (Token-2022).
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454800800},"value":[null]}}`))
				return
			}
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":454800800},"value":[{"owner":"` + solanaToken2022ProgramID + `","data":{"program":"spl-token-2022","parsed":{"type":"mint","info":{"decimals":6,"extensions":[
				{"extension":"metadataPointer","state":{}},
				{"extension":"tokenMetadata","state":{"name":"Tether USD","symbol":"USD₮"}}
			]}}}}]}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	txs, err := fetchSolanaRecent(context.Background(), NewCache(time.Minute), []string{srv.URL}, "USDT", userAddr, payHeads{Finalized: 454800800})
	if err != nil {
		t.Fatalf("fetchSolanaRecent Token-2022 fake token error: %v", err)
	}
	if len(txs) != 1 || txs[0].TokenTier != tierCounterfeit || txs[0].Amount != "5000" || txs[0].Counterparty != attackerAddr {
		t.Fatalf("fake token row = %+v, want tierCounterfeit 5000 from %s", txs, attackerAddr)
	}
}

func TestSolanaPrunedRPCFallsBackToArchivalForRecentAndHistory(t *testing.T) {
	const (
		userAddr = "6zZYgaSgSKtHT75tgMujtijKvFYmPSrkQMpSUMaVfgn3"
		userATA  = "G2vVEULz7dmTkbRNsfzx2MwG2rER8ABHERbBM7rSJvvX"
		peerAddr = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
		peerATA  = "5Q544fKrFoe6tsEbD7S8EmxGTJYAKtTVhAW5Q5pge4j1"
		usdcMint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	)

	t.Run("recent_falls_back_when_pruned_returns_empty", func(t *testing.T) {
		var prunedGetTxCalls, archivalRateLimitedOnce atomic.Int32
		pruned := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string `json:"method"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &req)
			switch req.Method {
			case "getSignaturesForAddress":
				// Pruned node has 0 signatures in its ~35h retention window.
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
			case "getTransaction":
				prunedGetTxCalls.Add(1)
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":null}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		defer pruned.Close()

		archival := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &req)
			switch req.Method {
			case "getSignaturesForAddress":
				var target string
				var cfg struct {
					Limit int `json:"limit"`
				}
				_ = json.Unmarshal(req.Params[0], &target)
				_ = json.Unmarshal(req.Params[1], &cfg)
				if cfg.Limit != paySolArchivalRecentMaxTxs {
					t.Errorf("archival getSignaturesForAddress limit = %d, want %d", cfg.Limit, paySolArchivalRecentMaxTxs)
				}
				if target == userATA {
					w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[
						{"signature":"sig_sweep_out","slot":453625525,"blockTime":1790916011,"err":null},
						{"signature":"sig_deposit_in","slot":453625479,"blockTime":1790915992,"err":null}
					]}`))
				} else {
					w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
				}
			case "getTransaction":
				if archivalRateLimitedOnce.CompareAndSwap(0, 1) {
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				var sig string
				_ = json.Unmarshal(req.Params[0], &sig)
				if sig == "sig_deposit_in" {
					w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
						"slot":453625479,"blockTime":1790915992,
						"transaction":{"message":{
							"accountKeys":["` + peerAddr + `","` + peerATA + `","` + userATA + `","` + solanaTokenProgramID + `"],
							"instructions":[{"program":"spl-token","parsed":{"type":"transferChecked","info":{
								"source":"` + peerATA + `","destination":"` + userATA + `","authority":"` + peerAddr + `",
								"mint":"` + usdcMint + `","tokenAmount":{"amount":"3095387960","decimals":6}
							}}}]
						}},
						"meta":{"err":null,"preTokenBalances":[
							{"accountIndex":1,"mint":"` + usdcMint + `","owner":"` + peerAddr + `","uiTokenAmount":{"amount":"3095387960","decimals":6}},
							{"accountIndex":2,"mint":"` + usdcMint + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"0","decimals":6}}
						],"postTokenBalances":[
							{"accountIndex":1,"mint":"` + usdcMint + `","owner":"` + peerAddr + `","uiTokenAmount":{"amount":"0","decimals":6}},
							{"accountIndex":2,"mint":"` + usdcMint + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"3095387960","decimals":6}}
						]}
					}}`))
					return
				}
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
					"slot":453625525,"blockTime":1790916011,
					"transaction":{"message":{
						"accountKeys":["` + userAddr + `","` + userATA + `","` + peerATA + `","` + solanaTokenProgramID + `"],
						"instructions":[{"program":"spl-token","parsed":{"type":"transferChecked","info":{
							"source":"` + userATA + `","destination":"` + peerATA + `","authority":"` + userAddr + `",
							"mint":"` + usdcMint + `","tokenAmount":{"amount":"3095387960","decimals":6}
						}}}]
					}},
					"meta":{"err":null,"preTokenBalances":[
						{"accountIndex":1,"mint":"` + usdcMint + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"3095387960","decimals":6}},
						{"accountIndex":2,"mint":"` + usdcMint + `","owner":"` + peerAddr + `","uiTokenAmount":{"amount":"0","decimals":6}}
					],"postTokenBalances":[
						{"accountIndex":1,"mint":"` + usdcMint + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"0","decimals":6}},
						{"accountIndex":2,"mint":"` + usdcMint + `","owner":"` + peerAddr + `","uiTokenAmount":{"amount":"3095387960","decimals":6}}
					]}
				}}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		defer archival.Close()

		heads := payHeads{Latest: 455192350, Safe: 455192348, Finalized: 455192300}
		txs, err := fetchSolanaRecent(context.Background(), NewCache(time.Minute), []string{pruned.URL, archival.URL}, "USDC", userAddr, heads)
		if err != nil {
			t.Fatalf("fetchSolanaRecent error: %v", err)
		}
		if len(txs) != 2 || txs[1].TxHash != "sig_deposit_in" || txs[1].Direction != "in" || txs[1].Amount != "3095.38796" {
			t.Fatalf("txs = %+v, want 2 txs with sig_deposit_in (in, 3095.38796 USDC)", txs)
		}
		if prunedGetTxCalls.Load() != 0 {
			t.Errorf("pruned getTransaction calls = %d, want 0 (archival sigs must route directly to archival RPC)", prunedGetTxCalls.Load())
		}
	})

	t.Run("history_continues_pagination_on_archival_after_pruned_cutoff", func(t *testing.T) {
		since := time.Unix(1790900000, 0).UTC()
		var archivalBeforeSeen atomic.Value

		pruned := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &req)
			switch req.Method {
			case "getSignaturesForAddress":
				var target string
				_ = json.Unmarshal(req.Params[0], &target)
				if target == userATA {
					// Returns 1 recent tx (< pageLimit) and stops at its 35h pruning boundary before sinceUnix.
					w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[
						{"signature":"sig_recent_1d","slot":455100000,"blockTime":1791400000,"err":null}
					]}`))
				} else {
					w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
				}
			case "getTransaction":
				var sig string
				_ = json.Unmarshal(req.Params[0], &sig)
				if sig != "sig_recent_1d" {
					t.Errorf("pruned RPC received getTransaction for %q, want only sig_recent_1d", sig)
				}
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
					"slot":455100000,"blockTime":1791400000,
					"transaction":{"message":{
						"accountKeys":["` + peerAddr + `","` + peerATA + `","` + userATA + `","` + solanaTokenProgramID + `"],
						"instructions":[{"program":"spl-token","parsed":{"type":"transferChecked","info":{
							"source":"` + peerATA + `","destination":"` + userATA + `","authority":"` + peerAddr + `",
							"mint":"` + usdcMint + `","tokenAmount":{"amount":"50000000","decimals":6}
						}}}]
					}},
					"meta":{"err":null}
				}}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		defer pruned.Close()

		archival := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &req)
			switch req.Method {
			case "getSignaturesForAddress":
				var target string
				var cfg struct {
					Before string `json:"before"`
				}
				_ = json.Unmarshal(req.Params[0], &target)
				_ = json.Unmarshal(req.Params[1], &cfg)
				if target == userATA {
					archivalBeforeSeen.Store(cfg.Before)
					w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[
						{"signature":"sig_archival_5d","slot":453625479,"blockTime":1790915992,"err":null},
						{"signature":"sig_older_than_7d","slot":452000000,"blockTime":1790800000,"err":null}
					]}`))
				} else {
					w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
				}
			case "getTransaction":
				var sig string
				_ = json.Unmarshal(req.Params[0], &sig)
				if sig != "sig_archival_5d" {
					t.Errorf("archival RPC received getTransaction for %q, want only sig_archival_5d", sig)
				}
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
					"slot":453625479,"blockTime":1790915992,
					"transaction":{"message":{
						"accountKeys":["` + peerAddr + `","` + peerATA + `","` + userATA + `","` + solanaTokenProgramID + `"],
						"instructions":[{"program":"spl-token","parsed":{"type":"transferChecked","info":{
							"source":"` + peerATA + `","destination":"` + userATA + `","authority":"` + peerAddr + `",
							"mint":"` + usdcMint + `","tokenAmount":{"amount":"3095387960","decimals":6}
						}}}]
					}},
					"meta":{"err":null}
				}}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		defer archival.Close()

		heads := payHeads{Latest: 455192350, Safe: 455192348, Finalized: 455192300}
		txs, scope, err := fetchSolanaHistory(context.Background(), NewCache(time.Minute), []string{pruned.URL, archival.URL}, "USDC", userAddr, since, heads)
		if err != nil {
			t.Fatalf("fetchSolanaHistory error: %v", err)
		}
		if got, _ := archivalBeforeSeen.Load().(string); got != "sig_recent_1d" {
			t.Errorf("archival getSignaturesForAddress before = %q, want %q", got, "sig_recent_1d")
		}
		if scope.Transactions != 2 || len(txs) != 2 {
			t.Fatalf("scope.Transactions=%d len(txs)=%d, want 2 and 2: %+v", scope.Transactions, len(txs), txs)
		}
		if txs[0].TxHash != "sig_recent_1d" || txs[1].TxHash != "sig_archival_5d" {
			t.Errorf("txs order = [%s, %s], want [sig_recent_1d, sig_archival_5d]", txs[0].TxHash, txs[1].TxHash)
		}
	})
}

func testSolMintPubkey(idx int) string {
	var b [32]byte
	b[0] = 0x55
	b[1] = 0xaa
	b[30] = byte(idx >> 8)
	b[31] = byte(idx & 0xff)
	return base58Encode(b[:])
}

func TestSolanaUnknownMintSymbolsChunksOver100AndSurfacesUnverifiedOnFailure(t *testing.T) {
	const (
		userAddr     = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		attackerAddr = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	)

	t.Run("chunks_over_100_mints_for_metaplex_and_token2022", func(t *testing.T) {
		const totalMints = 105
		raw := make([]rawSolTransfer, 0, totalMints)
		mints := make([]string, totalMints)
		pdaToMint := make(map[string]string, totalMints)
		for i := range totalMints {
			m := testSolMintPubkey(i + 1)
			mints[i] = m
			pda, err := deriveSolanaMetadataPDA(m)
			if err != nil {
				t.Fatalf("deriveSolanaMetadataPDA(%d): %v", i, err)
			}
			pdaToMint[pda] = m
			raw = append(raw, rawSolTransfer{
				txHash:       "sig_bulk",
				direction:    "in",
				timestamp:    "2026-10-20T12:00:00Z",
				rawAmount:    big.NewInt(1_000_000),
				decimals:     6,
				mint:         m,
				counterparty: attackerAddr,
				slot:         455000000,
			})
		}
		fakeMetaplexMint := mints[103]
		fakeToken2022Mint := mints[104]
		fakeMetaB64 := base64.StdEncoding.EncodeToString(buildMetaplexMetadataBytes("USD Coin", "USDC"))

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &req)
			if req.Method != "getMultipleAccounts" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var keys []string
			var cfg struct {
				Encoding string `json:"encoding"`
			}
			_ = json.Unmarshal(req.Params[0], &keys)
			_ = json.Unmarshal(req.Params[1], &cfg)
			if len(keys) > 100 {
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Too many inputs provided; max 100"}}`))
				return
			}
			var vals []string
			for _, k := range keys {
				if cfg.Encoding == "base64" {
					if pdaToMint[k] == fakeMetaplexMint {
						vals = append(vals, `{"data":["`+fakeMetaB64+`","base64"]}`)
					} else {
						vals = append(vals, `null`)
					}
				} else {
					if k == fakeToken2022Mint {
						vals = append(vals, `{"owner":"`+solanaToken2022ProgramID+`","data":{"program":"spl-token-2022","parsed":{"type":"mint","info":{"decimals":6,"extensions":[{"extension":"tokenMetadata","state":{"symbol":"USDC"}}]}}}}`)
					} else {
						vals = append(vals, `null`)
					}
				}
			}
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":455000010},"value":[` + strings.Join(vals, ",") + `]}}`))
		}))
		defer srv.Close()

		txs := finalizeSolanaPayTxs(context.Background(), NewCache(time.Minute), []string{srv.URL}, raw, "USDC")
		var foundMetaFake, found2022Fake int
		for _, tx := range txs {
			switch tx.TokenContract {
			case fakeMetaplexMint:
				if tx.TokenTier != tierCounterfeit {
					t.Errorf("chunk-2 Metaplex fake mint tier = %q, want %q", tx.TokenTier, tierCounterfeit)
				}
				foundMetaFake++
			case fakeToken2022Mint:
				if tx.TokenTier != tierCounterfeit {
					t.Errorf("chunk-2 Token-2022 fake mint tier = %q, want %q", tx.TokenTier, tierCounterfeit)
				}
				found2022Fake++
			default:
				if tx.TokenTier != tierOther {
					t.Errorf("junk mint %s tier = %q, want %q", tx.TokenContract, tx.TokenTier, tierOther)
				}
			}
		}
		if foundMetaFake != 1 || found2022Fake != 1 {
			t.Fatalf("foundMetaFake=%d found2022Fake=%d, want 1 and 1", foundMetaFake, found2022Fake)
		}
	})

	t.Run("surfaces_unverified_and_skips_cache_on_metadata_rpc_failure", func(t *testing.T) {
		fakeMint := testSolMintPubkey(999)
		attackerATA := testSolMintPubkey(998)
		userFakeATA := testSolMintPubkey(997)
		fakeMetaB64 := base64.StdEncoding.EncodeToString(buildMetaplexMetadataBytes("USD Coin", "USDC"))
		nowSec := time.Now().Unix() - 60

		var failMeta atomic.Bool
		failMeta.Store(true)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string            `json:"method"`
				Params []json.RawMessage `json:"params"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &req)
			switch req.Method {
			case "getSlot":
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":455000100}`))
			case "getAccountInfo":
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":455000100},"value":null}}`))
			case "getSignaturesForAddress":
				var target string
				_ = json.Unmarshal(req.Params[0], &target)
				if target == userAddr {
					w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"signature":"sig_unverified_fake","slot":455000050,"blockTime":` + strconv.FormatInt(nowSec, 10) + `,"err":null}]}`))
				} else {
					w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
				}
			case "getTransaction":
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
					"slot":455000050,"blockTime":` + strconv.FormatInt(nowSec, 10) + `,
					"transaction":{"message":{
						"accountKeys":["` + attackerAddr + `","` + attackerATA + `","` + userFakeATA + `","` + solanaTokenProgramID + `"],
						"instructions":[{"program":"spl-token","parsed":{"type":"transferChecked","info":{
							"source":"` + attackerATA + `","destination":"` + userFakeATA + `","authority":"` + attackerAddr + `",
							"mint":"` + fakeMint + `","tokenAmount":{"amount":"5000000000","decimals":6}
						}}}]
					}},
					"meta":{"err":null,"preTokenBalances":[
						{"accountIndex":1,"mint":"` + fakeMint + `","owner":"` + attackerAddr + `","uiTokenAmount":{"amount":"5000000000","decimals":6}},
						{"accountIndex":2,"mint":"` + fakeMint + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"0","decimals":6}}
					],"postTokenBalances":[
						{"accountIndex":1,"mint":"` + fakeMint + `","owner":"` + attackerAddr + `","uiTokenAmount":{"amount":"0","decimals":6}},
						{"accountIndex":2,"mint":"` + fakeMint + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"5000000000","decimals":6}}
					]}
				}}`))
			case "getMultipleAccounts":
				if failMeta.Load() {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"context":{"slot":455000100},"value":[{"data":["` + fakeMetaB64 + `","base64"]}]}}`))
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		}))
		defer srv.Close()

		h := newTestPaymentAPIHandler(t, map[string][]string{"sol": {srv.URL}}, nil)
		q := "asset=USDC&network=sol&address=" + userAddr

		// 1. Metadata RPC fails -> row must be surfaced as "unverified" (NOT "other"), solana_rpc source reports error, and history is NOT cached.
		rec := httptest.NewRecorder()
		h.PaymentCheckHistory(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?"+q, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("history status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var histResp payHistoryResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &histResp); err != nil {
			t.Fatalf("unmarshal history: %v", err)
		}
		if len(histResp.Txs) != 1 || histResp.Txs[0].TokenTier != tierUnverified {
			t.Fatalf("history txs on metadata RPC failure = %+v, want 1 row with TokenTier=unverified", histResp.Txs)
		}
		var solSrc riskSource
		for _, s := range histResp.Sources {
			if s.ID == "solana_rpc" {
				solSrc = s
			}
		}
		if solSrc.Status != "error" {
			t.Fatalf("solana_rpc source on metadata failure = %+v, want status=error", solSrc)
		}

		// 2. Metadata RPC recovers -> immediate next call must retry (not serve stale cache) and flag counterfeit.
		failMeta.Store(false)
		rec2 := httptest.NewRecorder()
		h.PaymentCheckHistory(rec2, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?"+q, nil))
		var histResp2 payHistoryResponse
		_ = json.Unmarshal(rec2.Body.Bytes(), &histResp2)
		if len(histResp2.Txs) != 1 || histResp2.Txs[0].TokenTier != tierCounterfeit {
			t.Fatalf("history txs after metadata RPC recovery = %+v, want tierCounterfeit", histResp2.Txs)
		}
	})
}

func TestSolanaZeroDecimalSPLTokenNotClobbered(t *testing.T) {
	const (
		userAddr     = "depMwrdSqn5y9fDkdotP4iGxTdxSaEHVE6QjnbcEmjN"
		attackerAddr = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	)
	zeroMint := testSolMintPubkey(501)
	zeroMintDelta := testSolMintPubkey(502)
	srcATA := testSolMintPubkey(503)
	dstATA := testSolMintPubkey(504)
	bt := int64(1791448500)

	var tx solTxResult
	tx.Slot = 455000200
	tx.BlockTime = &bt
	rawJSON := `{
		"slot":455000200,
		"blockTime":1791448500,
		"transaction":{"message":{
			"accountKeys":["` + attackerAddr + `","` + srcATA + `","` + dstATA + `","` + solanaTokenProgramID + `"],
			"instructions":[{
				"program":"spl-token",
				"parsed":{"type":"transferChecked","info":{
					"source":"` + srcATA + `",
					"destination":"` + dstATA + `",
					"authority":"` + attackerAddr + `",
					"mint":"` + zeroMint + `",
					"tokenAmount":{"amount":"100000000","decimals":0}
				}}
			}]
		}},
		"meta":{
			"err":null,
			"preTokenBalances":[
				{"accountIndex":1,"mint":"` + zeroMint + `","owner":"` + attackerAddr + `","uiTokenAmount":{"amount":"100000000","decimals":0}},
				{"accountIndex":2,"mint":"` + zeroMint + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"0","decimals":0}},
				{"accountIndex":1,"mint":"` + zeroMintDelta + `","owner":"` + attackerAddr + `","uiTokenAmount":{"amount":"50000","decimals":0}},
				{"accountIndex":2,"mint":"` + zeroMintDelta + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"0","decimals":0}}
			],
			"postTokenBalances":[
				{"accountIndex":1,"mint":"` + zeroMint + `","owner":"` + attackerAddr + `","uiTokenAmount":{"amount":"0","decimals":0}},
				{"accountIndex":2,"mint":"` + zeroMint + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"100000000","decimals":0}},
				{"accountIndex":1,"mint":"` + zeroMintDelta + `","owner":"` + attackerAddr + `","uiTokenAmount":{"amount":"0","decimals":0}},
				{"accountIndex":2,"mint":"` + zeroMintDelta + `","owner":"` + userAddr + `","uiTokenAmount":{"amount":"50000","decimals":0}}
			]
		}
	}`
	if err := json.Unmarshal([]byte(rawJSON), &tx); err != nil {
		t.Fatalf("unmarshal tx: %v", err)
	}
	transfers := parseSolTxTransfers("sig_zero_dec", &tx, "USDC", userAddr)
	if len(transfers) != 2 {
		t.Fatalf("len(transfers) = %d, want 2: %+v", len(transfers), transfers)
	}
	for _, tr := range transfers {
		if tr.decimals != 0 {
			t.Errorf("mint %s decimals = %d, want 0 (must not clobber 0-decimal SPL tokens to 6)", tr.mint, tr.decimals)
		}
	}
}

func TestSolanaHistoryProtectsATASignaturesBeyondSixWhenWalletNoisy(t *testing.T) {
	const userAddr = "6zZYgaSgSKtHT75tgMujtijKvFYmPSrkQMpSUMaVfgn3"
	userATA, err := deriveSolanaATA(userAddr, "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v")
	if err != nil {
		t.Fatalf("deriveSolanaATA: %v", err)
	}
	sinceUnix := int64(1790900000)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params []json.RawMessage `json:"params"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		var target string
		_ = json.Unmarshal(req.Params[0], &target)
		var rows []string
		if target == userATA {
			for i := range 12 {
				rows = append(rows, `{"signature":"ata_sig_`+strconv.Itoa(i)+`","slot":`+strconv.Itoa(400+i)+`,"blockTime":1791000000,"err":null}`)
			}
		} else {
			for i := range 35 {
				rows = append(rows, `{"signature":"wallet_spam_`+strconv.Itoa(i)+`","slot":`+strconv.Itoa(500+i)+`,"blockTime":1791100000,"err":null}`)
			}
		}
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[` + strings.Join(rows, ",") + `]}`))
	}))
	defer srv.Close()

	sigs, trunc, err := collectSolanaSignatures(context.Background(), []string{srv.URL}, "USDC", userAddr, sinceUnix, paySolHistoryMaxTxs, paySolSigPageSize)
	if err != nil {
		t.Fatalf("collectSolanaSignatures error: %v", err)
	}
	if !trunc {
		t.Errorf("trunc = false, want true when 47 sigs > 40 cap")
	}
	ataKept := 0
	for _, s := range sigs {
		if strings.HasPrefix(s.Signature, "ata_sig_") {
			ataKept++
		}
	}
	if ataKept != 12 {
		t.Fatalf("kept %d/12 canonical ATA signatures in /history (got %d total), want all 12 preserved instead of capped at 6", ataKept, len(sigs))
	}
}

func TestSolanaHistoryPreservesPrimarySignaturesWhenArchivalFails(t *testing.T) {
	const (
		userAddr = "6zZYgaSgSKtHT75tgMujtijKvFYmPSrkQMpSUMaVfgn3"
		userATA  = "G2vVEULz7dmTkbRNsfzx2MwG2rER8ABHERbBM7rSJvvX"
		peerAddr = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
		peerATA  = "5Q544fKrFoe6tsEbD7S8EmxGTJYAKtTVhAW5Q5pge4j1"
		usdcMint = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	)
	nowSec := time.Now().UTC().Unix() - 3600
	since := time.Unix(nowSec-5*86400, 0).UTC()

	pruned := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		switch req.Method {
		case "getSlot":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":455192300}`))
		case "getSignaturesForAddress":
			var target string
			_ = json.Unmarshal(req.Params[0], &target)
			if target == userATA {
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[{"signature":"sig_primary_1","slot":455100000,"blockTime":` + strconv.FormatInt(nowSec, 10) + `,"err":null}]}`))
			} else {
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
			}
		case "getTransaction":
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{
				"slot":455100000,"blockTime":` + strconv.FormatInt(nowSec, 10) + `,
				"transaction":{"message":{
					"accountKeys":["` + peerAddr + `","` + peerATA + `","` + userATA + `","` + solanaTokenProgramID + `"],
					"instructions":[{"program":"spl-token","parsed":{"type":"transferChecked","info":{
						"source":"` + peerATA + `","destination":"` + userATA + `","authority":"` + peerAddr + `",
						"mint":"` + usdcMint + `","tokenAmount":{"amount":"25000000","decimals":6}
					}}}]
				}},
				"meta":{"err":null}
			}}`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer pruned.Close()

	archivalDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer archivalDown.Close()

	txs, scope, err := fetchSolanaHistory(context.Background(), NewCache(time.Minute), []string{pruned.URL, archivalDown.URL}, "USDC", userAddr, since, payHeads{Finalized: 455192300})
	if err == nil || err.Error() != "upstream_http_502" {
		t.Fatalf("fetchSolanaHistory archival continuation failure err = %v, want upstream_http_502", err)
	}
	if len(txs) != 1 || txs[0].TxHash != "sig_primary_1" || scope.Truncated {
		t.Fatalf("got txs=%+v scope=%+v, want 1 tx (sig_primary_1) with scope.Truncated=false", txs, scope)
	}

	h := newTestPaymentAPIHandler(t, map[string][]string{"sol": {pruned.URL, archivalDown.URL}}, nil)
	rec := httptest.NewRecorder()
	h.PaymentCheckHistory(rec, httptest.NewRequest(http.MethodGet, "/api/opendata/crypto/payment-check/history?asset=USDC&network=sol&address="+userAddr, nil))
	var histResp payHistoryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &histResp); err != nil {
		t.Fatalf("unmarshal history: %v", err)
	}
	if len(histResp.Txs) != 1 || histResp.Txs[0].TxHash != "sig_primary_1" {
		t.Fatalf("handler Txs = %+v, want [sig_primary_1] preserved", histResp.Txs)
	}
	if histResp.Scope.Truncated {
		t.Fatalf("handler Scope.Truncated = true, want false (archival RPC error is not a 40-tx cap truncation)")
	}
	var solSrc riskSource
	for _, s := range histResp.Sources {
		if s.ID == "solana_rpc" {
			solSrc = s
		}
	}
	if solSrc.Status != "error" || solSrc.Error != "upstream_http_502" {
		t.Fatalf("solana_rpc source = %+v, want status=error error=upstream_http_502", solSrc)
	}
}
