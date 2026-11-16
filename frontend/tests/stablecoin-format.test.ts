// Stablecoin formatters: null renders "—", never 0 (stablecoin.md §7, §12.1);
// units are always visible (§7.3).
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { join, dirname } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  fmtBps,
  fmtDateTime,
  fmtMoney,
  fmtNative,
  fmtPrice,
  fmtShortAddr,
  fmtTimeHM,
  fmtEurcBool,
  computeEurMarketStats,
} from '../src/opendata/stablecoin/format.ts';

test('missing values render as a dash, never 0', () => {
  for (const v of [null, undefined, Number.NaN]) {
    assert.equal(fmtBps(v), '—');
    assert.equal(fmtPrice(v, 'USD'), '—');
    assert.equal(fmtNative(v, 'USDT'), '—');
    assert.equal(fmtMoney(v, 'EUR'), '—');
  }
  assert.equal(fmtTimeHM(''), '—');
  assert.equal(fmtTimeHM(undefined), '—');
  assert.equal(fmtTimeHM('not a time'), '—');
  assert.equal(fmtDateTime(undefined), '—');
  assert.equal(fmtShortAddr(null), '—');
});

test('bps carry a sign and the unit', () => {
  assert.equal(fmtBps(-11.24), '-11.2 bps');
  assert.equal(fmtBps(3), '+3.0 bps');
  assert.equal(fmtBps(0), '0.0 bps');
  assert.equal(fmtBps(-1947.4, 0), '-1,947 bps');
  assert.equal(fmtBps(12.345, 2, false), '12.35 bps');
});

test('prices are in the asset numéraire', () => {
  assert.equal(fmtPrice(0.99987, 'USD'), '$0.99987');
  assert.equal(fmtPrice(1.00012, 'EUR'), '€1.00012');
  assert.equal(fmtPrice(1.0001, 'USDT'), '1.00010 USDT');
});

test('native amounts are compact with the token unit', () => {
  assert.equal(fmtNative(183_545_469_669.19, 'USDT'), '183.55B USDT');
  assert.equal(fmtNative(440_120_000, 'EURC'), '440.12M EURC');
  assert.equal(fmtNative(-2.5e9, 'USDC'), '-2.50B USDC');
  assert.equal(fmtNative(1234.5, 'USDT'), '1,235 USDT');
  assert.equal(fmtNative(12.5, 'USDT'), '12.50 USDT');
});

test('money uses $ or €', () => {
  assert.equal(fmtMoney(1.2e9, 'EUR'), '€1.20B');
  assert.equal(fmtMoney(312.6e9, 'USD'), '$312.60B');
  assert.equal(fmtMoney(-5e6, 'USD'), '-$5.00M');
  assert.equal(fmtMoney(0.0123, 'USD', 4), '$0.0123');
});

test('times are UTC', () => {
  assert.equal(fmtTimeHM('2026-10-19T13:20:00Z'), '13:20 UTC');
  assert.equal(fmtDateTime('2026-10-19T03:05:00Z'), '2026-10-19 03:05 UTC');
});

test('addresses are shortened, not altered', () => {
  assert.equal(fmtShortAddr('0xdac17f958d2ee523a2206206994597c13d831ec7'), '0xdac1…1ec7');
  assert.equal(fmtShortAddr('TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t'), 'TR7NHq…Lj6t');
  assert.equal(fmtShortAddr('short'), 'short');
});

test('watchlist MarketTable renders row notes alongside — for unreliable aggregator prices', () => {
  const dir = dirname(fileURLToPath(import.meta.url));
  const overviewSrc = readFileSync(join(dir, '../src/opendata/stablecoin/OverviewTab.tsx'), 'utf8');
  assert.ok(
    overviewSrc.includes('r.note') && overviewSrc.includes('fmtBps(r.dev_bps)'),
    'MarketTable must render r.note when a watchlist row has an unreliable aggregator price',
  );
});

test('PegTab Depeg days table shows close deviation, VWAP deviation, and classified deviation, and last deviation names threshold and source', () => {
  const dir = dirname(fileURLToPath(import.meta.url));
  const pegSrc = readFileSync(join(dir, '../src/opendata/stablecoin/PegTab.tsx'), 'utf8');
  assert.ok(
    pegSrc.includes('vwap_dev_bps') &&
      pegSrc.includes('VWAP deviation') &&
      pegSrc.includes('source_label') &&
      pegSrc.includes('a.last_deviation') &&
      !pegSrc.includes('last_ge_100'),
    'PegTab must render VWAP deviation and classified deviation in Depeg days and use last_deviation with source_label/threshold_bps in the headline',
  );
});

test('absent EURC booleans render as a dash, never no (M5)', () => {
  assert.equal(fmtEurcBool(undefined, 'S1 is capped at warning'), '—');
  assert.equal(fmtEurcBool(null, 'S1 is capped at warning'), '—');
  assert.equal(fmtEurcBool(false, 'S1 is capped at warning'), 'no: S1 is capped at warning');
  assert.equal(fmtEurcBool(true, 'S1 is capped at warning'), 'yes');
  assert.equal(fmtEurcBool(undefined, undefined, 'derived inputs share the FX venues'), '—');
  assert.equal(fmtEurcBool(false, undefined, 'derived inputs share the FX venues'), 'no');
  assert.equal(fmtEurcBool(true, undefined, 'derived inputs share the FX venues'), 'yes: derived inputs share the FX venues');
  const dir = dirname(fileURLToPath(import.meta.url));
  const pegSrc = readFileSync(join(dir, '../src/opendata/stablecoin/PegTab.tsx'), 'utf8');
  assert.ok(pegSrc.includes('fmtEurcBool('), 'PegTab EurcMode must use fmtEurcBool');
});

test('EUR market share and total come from USD supply, and native total shows a dash when any EUR coin lacks native supply (M6)', () => {
  const partial = computeEurMarketStats([
    { core: 'eurc', numeraire: 'EUR', circulating_native: 400_000_000, circulating_usd: 440_000_000 },
    { numeraire: 'EUR', circulating_native: null, circulating_usd: 110_000_000 },
  ]);
  assert.equal(partial.sharePct, '80.0%');
  assert.equal(partial.totalUsd, '$550.00M');
  assert.equal(partial.nativeTotal, '—');
  assert.equal(partial.nativeSub, '1 of 2 coins have native supply');

  const complete = computeEurMarketStats([
    { core: 'eurc', numeraire: 'EUR', circulating_native: 400_000_000, circulating_usd: 440_000_000 },
    { numeraire: 'EUR', circulating_native: 100_000_000, circulating_usd: 110_000_000 },
  ]);
  assert.equal(complete.sharePct, '80.0%');
  assert.equal(complete.nativeTotal, '€500.00M');
  assert.equal(complete.nativeSub, '2 coins');

  const dir = dirname(fileURLToPath(import.meta.url));
  const supplySrc = readFileSync(join(dir, '../src/opendata/stablecoin/SupplyTab.tsx'), 'utf8');
  assert.ok(supplySrc.includes('computeEurMarketStats('), 'SupplyTab must use computeEurMarketStats');
});

test("PegTab renders missing minutes_ge_100 as '—', never 0 (L10)", () => {
  const dir = dirname(fileURLToPath(import.meta.url));
  const pegSrc = readFileSync(join(dir, '../src/opendata/stablecoin/PegTab.tsx'), 'utf8');
  assert.ok(!pegSrc.includes('minutes_ge_100 ?? 0'), 'PegTab must not fall back minutes_ge_100 to 0');
  assert.ok(pegSrc.includes("minutes_ge_100 ?? '—'"), "PegTab must fall back minutes_ge_100 to '—'");
});

test('H4: SupplyTab onchainSum excludes bridged tier rows to prevent double-counting L2 bridged tokens', async () => {
  const mod = (await import('../src/opendata/stablecoin/format.ts')) as Record<string, unknown>;
  assert.equal(typeof mod.sumVerifiedNativeOnchain, 'function', 'format.ts must export sumVerifiedNativeOnchain');
  const sumVerifiedNativeOnchain = mod.sumVerifiedNativeOnchain as (
    rows: { verified: boolean; tier?: string; onchain_total_native: number | null }[],
  ) => { total: number | null; chains: number };

  const res = sumVerifiedNativeOnchain([
    { verified: true, tier: 'native', onchain_total_native: 30_000_000_000 },
    { verified: true, tier: 'native', onchain_total_native: 2_500_000_000 },
    { verified: true, tier: 'bridged', onchain_total_native: 400_000_000 },
    { verified: false, tier: 'native', onchain_total_native: 999_000_000 },
  ]);
  assert.equal(res.chains, 2);
  assert.equal(res.total, 32_500_000_000);

  const dir = dirname(fileURLToPath(import.meta.url));
  const supplySrc = readFileSync(join(dir, '../src/opendata/stablecoin/SupplyTab.tsx'), 'utf8');
  assert.ok(supplySrc.includes('sumVerifiedNativeOnchain('), 'SupplyTab must use sumVerifiedNativeOnchain');
});

test('S-C1, S-H7, S-M4: format.ts stays zero-import, negative EUR formats as -€, Controls flags unverified RPCs, and Peg/Overview/Chains/Reserves guard edge states', () => {
  const dir = dirname(fileURLToPath(import.meta.url));
  const fmtSrc = readFileSync(join(dir, '../src/opendata/stablecoin/format.ts'), 'utf8');
  assert.ok(!/^\s*import\s/m.test(fmtSrc), 'stablecoin/format.ts must remain strictly zero-import');

  assert.equal(fmtNative(-5_000_000, 'EUR'), '-€5.00M');
  assert.equal(fmtNative(-5_000_000, 'USD'), '-$5.00M');
  assert.equal(fmtMoney(-5_000_000, 'EUR', 0), '-€5.00M');

  const controlTableSrc = readFileSync(join(dir, '../src/opendata/stablecoin/ControlTable.tsx'), 'utf8');
  const controlsTabSrc = readFileSync(join(dir, '../src/opendata/stablecoin/ControlsTab.tsx'), 'utf8');
  const pegSrc = readFileSync(join(dir, '../src/opendata/stablecoin/PegTab.tsx'), 'utf8');
  const overviewSrc = readFileSync(join(dir, '../src/opendata/stablecoin/OverviewTab.tsx'), 'utf8');
  const chainsSrc = readFileSync(join(dir, '../src/opendata/stablecoin/ChainsTab.tsx'), 'utf8');
  const reservesSrc = readFileSync(join(dir, '../src/opendata/stablecoin/ReservesTab.tsx'), 'utf8');

  assert.ok(
    controlTableSrc.includes('RPC Error') &&
      controlTableSrc.includes('Unverified') &&
      controlsTabSrc.includes('data.stale'),
    'ControlTable and ControlsTab must surface RPC Error / Unverified states rather than masking stale RPCs as Normal',
  );
  assert.ok(
    pegSrc.includes('peg.history_error') &&
      pegSrc.includes('Number.isFinite(v.min)') &&
      pegSrc.includes('lt: b.max') &&
      pegSrc.includes('day >= x.date && day <= (x.end_date || x.date)'),
    'PegTab must surface history_error, guard NaN axis bounds, use half-open gte/lt heatmap bins, and match multi-day depeg annotations',
  );
  assert.ok(
    !overviewSrc.includes('r.issuer_circulating_native ?? r.aggregator_circulating_native') &&
      chainsSrc.includes('· DefiLlama') &&
      chainsSrc.includes('onchain.supply_events') &&
      reservesSrc.includes('r.entity || r.as_of || r.source_url'),
    'OverviewTab must keep supply history methodology consistent, ChainsTab must badge DefiLlama fallbacks and render supply_events, and ReservesTab must guard empty regime metadata',
  );
});
