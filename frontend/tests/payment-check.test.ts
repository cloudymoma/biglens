import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import * as payCheck from '../src/opendata/crypto/paymentCheck.ts';
const { historyMissingLatestTx } = payCheck;

const tabUrl = new URL('../src/opendata/crypto/PaymentCheckTab.tsx', import.meta.url);
const livePanelsUrl = new URL('../src/opendata/crypto/PaymentLivePanels.tsx', import.meta.url);
const historyUrl = new URL('../src/opendata/crypto/PaymentHistory.tsx', import.meta.url);

test('historyMissingLatestTx detects when 7d history lags behind /live latest payment (R2)', () => {
  // Missing recent payment inside 7d window -> retry needed.
  assert.equal(
    historyMissingLatestTx(
      { since: '2026-10-20T00:00:00Z', txs: [{ tx_hash: '0xold' } as never] },
      { tx_hash: '0xNEW', timestamp: '2026-10-26T12:00:00Z' },
    ),
    true,
  );

  // Unconfirmed / unsettled tx without block timestamp -> brand new, retry needed.
  assert.equal(
    historyMissingLatestTx(
      { since: '2026-10-20T00:00:00Z', txs: [] },
      { tx_hash: 'mempool_0conf', timestamp: '' },
    ),
    true,
  );

  // Already present (case-insensitive hash match) -> no retry.
  assert.equal(
    historyMissingLatestTx(
      { since: '2026-10-20T00:00:00Z', txs: [{ tx_hash: '0xnew' } as never] },
      { tx_hash: '0xNEW', timestamp: '2026-10-26T12:00:00Z' },
    ),
    false,
  );

  // Older than 7d `since` cutoff (e.g. getPayRecent on idle BTC/TRON address) -> outside history window, no retry loop.
  assert.equal(
    historyMissingLatestTx(
      { since: '2026-10-20T00:00:00Z', txs: [] },
      { tx_hash: 'old_30d_tx', timestamp: '2026-09-25T00:00:00Z' },
    ),
    false,
  );

  // Truncated 1,000-row history: tx at or older than oldest returned row must NOT trigger endless poll refetches.
  assert.equal(
    historyMissingLatestTx(
      {
        since: '2026-10-20T00:00:00Z',
        scope: { truncated: true },
        txs: [
          { tx_hash: '0xrow1', timestamp: '2026-10-26T12:10:00Z' } as never,
          { tx_hash: '0xrow1000', timestamp: '2026-10-26T12:00:00Z' } as never,
        ],
      },
      { tx_hash: '0xrow1001', timestamp: '2026-10-26T11:55:00Z' },
    ),
    false,
  );

  // Truncated 1,000-row history: brand-new tx newer than oldest returned row MUST still trigger refresh.
  assert.equal(
    historyMissingLatestTx(
      {
        since: '2026-10-20T00:00:00Z',
        scope: { truncated: true },
        txs: [
          { tx_hash: '0xrow1', timestamp: '2026-10-26T12:10:00Z' } as never,
          { tx_hash: '0xrow1000', timestamp: '2026-10-26T12:00:00Z' } as never,
        ],
      },
      { tx_hash: '0xbrand_new', timestamp: '2026-10-26T12:12:00Z' },
    ),
    true,
  );
});

test('PaymentCheckTab avoids stuck historyLoading on poll error, avoids self-aborting slow retries, and refreshes stale initial history (R2)', () => {
  const src = readFileSync(tabUrl, 'utf8');
  // Must not have a catch block on fetchPaymentHistory that omits setHistoryLoading(false).
  const historyFetchCalls = src.split('fetchPaymentHistory(').length - 1;
  assert.equal(
    historyFetchCalls,
    1,
    `PaymentCheckTab should funnel all fetchPaymentHistory calls through one shared loader so error/loading cleanup is consistent (found ${historyFetchCalls})`,
  );
  assert.ok(
    src.includes('histInFlightRef'),
    'PaymentCheckTab must track in-flight history request so 5s polling does not repeatedly abort slow >5s history retries',
  );
  assert.ok(
    src.includes('missingRetryHashRef'),
    'PaymentCheckTab initial loadLive must also refresh history once when warm cached history is missing d.latest',
  );
  assert.ok(
    src.includes('history_warm === false'),
    'PaymentCheckTab pollOnce must refresh history when server reports history_warm === false',
  );
});

test('shouldHideNoiseRow never hides unverified Solana mints while hiding unrelated other tokens', () => {
  const fn = (payCheck as Record<string, unknown>).shouldHideNoiseRow as
    | ((tx: Record<string, unknown>) => boolean)
    | undefined;
  assert.equal(typeof fn, 'function', 'shouldHideNoiseRow must be exported from paymentCheck.ts');
  assert.equal(
    fn!({ level: 'FINALIZED', token_tier: 'other', flags: [] }),
    true,
    'unrelated other tier without risk flags is hidden by default',
  );
  assert.equal(
    fn!({ level: 'FINALIZED', token_tier: 'unverified', flags: [] }),
    false,
    'unverified mint tier must never be hidden as noise',
  );
  const badge = payCheck.tierBadgeInfo('unverified' as never);
  assert.match(badge.label, /unverified/i);
});

test('TRON finalized block=0 and EVM missing-timestamp rows are not mislabeled as 0-conf mempool', () => {
  const fmtBlock = (payCheck as Record<string, unknown>).formatTxBlockCell as
    | ((tx: { block: number; level: string }, network: string) => string)
    | undefined;
  const fmtTime = (payCheck as Record<string, unknown>).formatTxTimeCell as
    | ((tx: { timestamp: string; block: number }, network: string) => string)
    | undefined;
  const fmtRel = (payCheck as Record<string, unknown>).formatHeadRelation as
    | ((tx: { block: number; level: string }, network: string, heads?: unknown) => string)
    | undefined;
  assert.equal(typeof fmtBlock, 'function');
  assert.equal(typeof fmtTime, 'function');
  assert.equal(typeof fmtRel, 'function');

  // Solidified TRON TRC-20 row has block=0 and level=FINALIZED -> never "0 conf (mempool)"
  assert.doesNotMatch(fmtBlock!({ block: 0, level: 'FINALIZED' }, 'tron'), /mempool|0 conf/i);
  assert.doesNotMatch(fmtRel!({ block: 0, level: 'FINALIZED' }, 'tron'), /mempool|0 confirmations/i);

  // BTC 0-conf mempool row still shows 0 conf (mempool)
  assert.equal(fmtBlock!({ block: 0, level: 'DANGER' }, 'btc'), '0 conf (mempool)');
  assert.equal(fmtTime!({ timestamp: '', block: 0 }, 'btc'), '0 conf');

  // Mined EVM eth_getLogs row without blockTimestamp (block > 0, timestamp == '') shows dash, not '0 conf'
  assert.equal(fmtTime!({ timestamp: '', block: 21000005 }, 'eth'), '—');
});

test('computeTxConfirmations returns null when heads.latest === 0 instead of fabricated 1 confirmation', () => {
  const fn = (payCheck as Record<string, unknown>).computeTxConfirmations as
    | ((tx: { block: number }, network: string, heads: { latest: number }) => number | null)
    | undefined;
  assert.equal(typeof fn, 'function');
  assert.equal(fn!({ block: 21000000 }, 'eth', { latest: 0 }), null);
  assert.equal(fn!({ block: 21000000 }, 'eth', { latest: 21000004 }), 5);
  assert.equal(fn!({ block: 0 }, 'btc', { latest: 970600 }), 0);
  assert.equal(fn!({ block: 455000000 }, 'sol', { latest: 455000010 }), null);
});

test('PaymentLatestCard guards empty tx.counterparty, truncation copy is network-aware, and History surfaces secondary source errors & stable row keys', () => {
  const fmtTrunc = (payCheck as Record<string, unknown>).formatHistoryTruncationNote as
    | ((network: string, scope: { truncated: boolean; truncated_failed_outgoing?: boolean }) => string)
    | undefined;
  const sumSrc = (payCheck as Record<string, unknown>).summarizeHistorySourceErrors as
    | ((
        network: string,
        sources: Array<{ id: string; status: string; error?: string }>,
      ) => { primaryError: string; degradedNotice: string })
    | undefined;
  assert.equal(typeof fmtTrunc, 'function');
  assert.equal(typeof sumSrc, 'function');

  assert.match(fmtTrunc!('sol', { truncated: true }), /40/);
  assert.match(fmtTrunc!('btc', { truncated: true }), /200/);
  assert.match(fmtTrunc!('eth', { truncated: true }), /1,000/);
  assert.match(fmtTrunc!('tron', { truncated: false, truncated_failed_outgoing: true }), /failed outgoing/i);

  const deg = sumSrc!('eth', [
    { id: 'blockscout', status: 'ok' },
    { id: 'rpc', status: 'error', error: 'timeout' },
    { id: 'local', status: 'error', error: 'unavailable' },
  ]);
  assert.equal(deg.primaryError, '');
  assert.match(deg.degradedNotice, /Chain RPC/i);
  assert.match(deg.degradedNotice, /Local lists/i);

  const liveSrc = readFileSync(livePanelsUrl, 'utf8');
  assert.ok(
    liveSrc.includes('tx.counterparty ?'),
    'PaymentLatestCard must guard empty tx.counterparty before mounting PayerCleanlinessSection',
  );

  const histSrc = readFileSync(historyUrl, 'utf8');
  assert.ok(
    !histSrc.includes(':${idx}`'),
    'PaymentHistory rowKey must not append filtered array index :idx',
  );
  assert.match(
    payCheck.FLAG_META.sent_to_lookalike.description,
    /reverted|failed|attempt/i,
    'sent_to_lookalike flag description should cover failed/reverted outgoing attempts as well as succeeded transfers',
  );
});

test('Step 2 alerts, checksum_warning banner, and tron_permission source label are wired cleanly', () => {
  const addrLabel = (payCheck as Record<string, unknown>).alertAddressLabel as
    | ((code: string) => string)
    | undefined;
  assert.equal(typeof addrLabel, 'function', 'alertAddressLabel must be exported from paymentCheck.ts');
  assert.equal(addrLabel!('own_address_eip7702'), 'contract');
  assert.equal(addrLabel!('own_address_ata_owner'), 'owner');
  assert.equal(addrLabel!('own_address_ata_delegate'), 'delegate');
  assert.equal(addrLabel!('own_address_tron_permission'), 'signer');
  assert.equal(addrLabel!('counterparty_listed'), 'counterparty');

  assert.match(
    payCheck.PAY_SOURCE_LABELS.tron_permission ?? '',
    /TRON permission/i,
    'PAY_SOURCE_LABELS must define human-readable label for tron_permission',
  );

  const tabSrc = readFileSync(tabUrl, 'utf8');
  const liveSrc = readFileSync(livePanelsUrl, 'utf8');
  assert.ok(
    tabSrc.includes('checksum_warning') && liveSrc.includes('EIP-55'),
    'PaymentCheckTab and PaymentLivePanels must render live.checksum_warning EIP-55 warning banner',
  );
  assert.ok(
    liveSrc.includes('alertAddressLabel(a.code)'),
    'PaymentAlertsBanner must use alertAddressLabel(a.code) instead of hardcoding "contract" on non-contract alerts',
  );
});

test('Step 3 BTC multi-input incoming transfers surface co-input addresses in Latest and Detail panels', () => {
  const liveSrc = readFileSync(livePanelsUrl, 'utf8');
  const detailSrc = readFileSync(new URL('../src/opendata/crypto/PaymentTxDetail.tsx', import.meta.url), 'utf8');
  assert.ok(
    liveSrc.includes('input_addresses') && detailSrc.includes('input_addresses'),
    'PaymentLivePanels and PaymentTxDetail must surface tx.input_addresses on multi-input BTC transfers',
  );
  assert.equal(
    payCheck.formatPayError('indexed_rpc_disabled'),
    'indexed RPC disabled on endpoint',
  );
});
